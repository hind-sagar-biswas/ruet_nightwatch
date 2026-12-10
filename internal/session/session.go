package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"ruet_nightwatch/internal/model"
	"ruet_nightwatch/internal/validate"
)

// EventProcessor executes a validated, in-order event for a session and returns the HTTP status and JSON body.
// The session guarantees sequential execution per session_id for the duration of this call.
type EventProcessor func(ctx context.Context, state any, ev *model.Event) (status int, body []byte, nextState any)

// ackBody is the canonical non-money ACK response body.
var ackBody = mustMarshal(model.DecisionResponse{
	Decision:     model.DecisionAck,
	ReasonCodes:  []string{model.ReasonNone},
	MatchedRules: []string{},
	Actions:      []model.Action{},
})

// Manager isolates state per session_id and routes incoming /decide payloads.
type Manager struct {
	mu        sync.RWMutex
	sessions  map[string]*Session
	processor EventProcessor
}

// NewManager constructs a session Manager using the given in-order EventProcessor.
// If processor is nil, a default ACK-for-non-money processor is used.
func NewManager(processor EventProcessor) *Manager {
	if processor == nil {
		processor = DefaultACKProcessor
	}
	return &Manager{
		sessions:  make(map[string]*Session),
		processor: processor,
	}
}

// DefaultACKProcessor handles non-money events with ACK and returns 501 for money events until the engine is wired.
func DefaultACKProcessor(ctx context.Context, state any, ev *model.Event) (int, []byte, any) {
	if !model.IsMoneyEvent(ev.Type) {
		return http.StatusOK, ackBody, state
	}
	return http.StatusNotImplemented, mustErrorBody("ENGINE_NOT_WIRED"), state
}

// HandleRequest validates rawBody, resolves the isolated session, enforces per-session seq ordering,
// and returns the HTTP status code and JSON response body.
func (m *Manager) HandleRequest(ctx context.Context, rawBody []byte) (int, []byte) {
	ev, err := validate.ParseAndValidateEvent(rawBody)
	if err != nil {
		var ve *validate.ValidationError
		if errors.As(err, &ve) {
			return http.StatusBadRequest, mustErrorBody(ve.Code)
		}
		return http.StatusBadRequest, mustErrorBody(model.ErrMalformedJSON)
	}

	sess, errCode := m.getOrCreateSession(ev)
	if errCode != "" {
		return http.StatusBadRequest, mustErrorBody(errCode)
	}

	if err := validate.ValidateAccounts(ev, sess.knownAccounts); err != nil {
		var ve *validate.ValidationError
		if errors.As(err, &ve) {
			return http.StatusBadRequest, mustErrorBody(ve.Code)
		}
		return http.StatusBadRequest, mustErrorBody(model.ErrUnknownAccount)
	}

	return sess.processEvent(ctx, ev, m.processor)
}

func (m *Manager) getOrCreateSession(ev *model.Event) (*Session, string) {
	m.mu.RLock()
	sess, ok := m.sessions[ev.SessionID]
	m.mu.RUnlock()
	if ok {
		return sess, ""
	}

	if ev.Type != model.EventSessionStart {
		return nil, model.ErrUnknownSession
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if sess, ok := m.sessions[ev.SessionID]; ok {
		return sess, ""
	}

	known := make(map[string]struct{}, len(ev.Config.Accounts))
	for _, acct := range ev.Config.Accounts {
		known[acct.AccountID] = struct{}{}
	}

	sess = &Session{
		id:            ev.SessionID,
		knownAccounts: known,
		gapTimeout:    time.Duration(ev.Config.GapTimeoutMS) * time.Millisecond,
		notifyCh:      make(chan struct{}),
		nextSeq:       1,
		records:       make(map[int64]seqRecord),
		skipped:       make(map[int64]bool),
	}
	m.sessions[ev.SessionID] = sess
	return sess, ""
}

type seqRecord struct {
	status           int
	body             []byte
	canonicalPayload []byte
}

// Session manages ordering, OOO holdback, idempotency, and isolated state for a single night.
type Session struct {
	id            string
	knownAccounts map[string]struct{}
	gapTimeout    time.Duration

	mu          sync.Mutex
	notifyCh    chan struct{}
	nextSeq     int64
	inFlightSeq int64
	gapSeq      int64
	gapDeadline time.Time
	records     map[int64]seqRecord
	skipped     map[int64]bool
	state       any
}

func (s *Session) broadcastLocked() {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func (s *Session) processEvent(ctx context.Context, ev *model.Event, processor EventProcessor) (int, []byte) {
	for {
		s.mu.Lock()

		// 1. Duplicate / conflict check for any seq that already took its turn.
		if rec, exists := s.records[ev.Seq]; exists {
			s.mu.Unlock()
			if bytes.Equal(rec.canonicalPayload, ev.CanonicalPayload) {
				return rec.status, rec.body
			}
			return http.StatusConflict, mustErrorBody(model.ErrPayloadMismatch)
		}

		// 2. Late arrival for a skipped gap slot.
		if ev.Seq < s.nextSeq || s.skipped[ev.Seq] {
			s.mu.Unlock()
			return http.StatusConflict, mustErrorBody(model.ErrStaleSeq)
		}

		// 3. Ready to execute in strict seq order.
		if ev.Seq == s.nextSeq && s.inFlightSeq == 0 {
			s.inFlightSeq = ev.Seq
			s.gapSeq = 0
			stateSnapshot := s.state
			s.mu.Unlock()

			status, body, nextState := processor(ctx, stateSnapshot, ev)

			s.mu.Lock()
			s.state = nextState
			s.records[ev.Seq] = seqRecord{
				status:           status,
				body:             append([]byte(nil), body...),
				canonicalPayload: ev.CanonicalPayload,
			}
			s.inFlightSeq = 0
			s.nextSeq++
			s.gapSeq = 0
			s.broadcastLocked()
			s.mu.Unlock()

			return status, body
		}

		// 4. Either ev.Seq > s.nextSeq (out-of-order) or our own seq is currently inFlight.
		ch := s.notifyCh
		var timer *time.Timer
		var timerCh <-chan time.Time

		if ev.Seq > s.nextSeq && s.inFlightSeq == 0 {
			if s.gapSeq != s.nextSeq {
				s.gapSeq = s.nextSeq
				s.gapDeadline = time.Now().Add(s.gapTimeout)
			}
			waitDur := time.Until(s.gapDeadline)
			if waitDur <= 0 {
				s.skipped[s.nextSeq] = true
				s.nextSeq++
				s.gapSeq = 0
				s.broadcastLocked()
				s.mu.Unlock()
				continue
			}
			timer = time.NewTimer(waitDur)
			timerCh = timer.C
		}

		s.mu.Unlock()

		select {
		case <-ch:
			if timer != nil {
				timer.Stop()
			}
		case <-timerCh:
			s.mu.Lock()
			if s.inFlightSeq == 0 && s.gapSeq == s.nextSeq && !time.Now().Before(s.gapDeadline) {
				s.skipped[s.nextSeq] = true
				s.nextSeq++
				s.gapSeq = 0
				s.broadcastLocked()
			}
			s.mu.Unlock()
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return http.StatusGatewayTimeout, mustErrorBody("REQUEST_TIMEOUT")
		}
	}
}

func mustErrorBody(code string) []byte {
	return mustMarshal(struct {
		Error string `json:"error"`
	}{Error: code})
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
