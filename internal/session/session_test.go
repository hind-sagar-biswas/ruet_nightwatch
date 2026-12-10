package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"ruet_nightwatch/internal/model"
)

func sessionStartJSON(sessionID string, gapTimeoutMS int64) []byte {
	return []byte(fmt.Sprintf(`{
		"session_id":%q,"seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":%d,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":10000}],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`, sessionID, gapTimeoutMS))
}

func simSwapJSON(sessionID string, seq int64) []byte {
	sec := seq % 60
	min := seq / 60
	return []byte(fmt.Sprintf(`{
		"session_id":%q,"seq":%d,"type":"SIM_SWAP",
		"ts":"2026-12-10T22:%02d:%02d+06:00","received_at":"2026-12-10T22:%02d:%02d+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"}
	}`, sessionID, seq, min+1, sec, min+1, sec))
}

func billPayJSON(sessionID string, seq int64, accountID string, amount int64) []byte {
	return []byte(fmt.Sprintf(`{
		"session_id":%q,"seq":%d,"type":"BILL_PAY",
		"ts":"2026-12-10T22:05:00+06:00","received_at":"2026-12-10T22:05:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":%q,"amount":%d,"biller_category":"ELECTRICITY"
	}`, sessionID, seq, accountID, amount))
}

func decodeErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal error body %s: %v", string(body), err)
	}
	return m["error"]
}

func TestUnknownSessionAnd400DoesNotConsumeSeq(t *testing.T) {
	t.Parallel()

	mgr := NewManager(nil)
	ctx := context.Background()

	// Non-SESSION_START before SESSION_START -> 400 UNKNOWN_SESSION.
	st, body := mgr.HandleRequest(ctx, simSwapJSON("S-1", 1))
	if st != http.StatusBadRequest || decodeErrorCode(t, body) != model.ErrUnknownSession {
		t.Fatalf("got %d %s, want 400 UNKNOWN_SESSION", st, string(body))
	}

	// Real SESSION_START at seq=1 still succeeds.
	st, body = mgr.HandleRequest(ctx, sessionStartJSON("S-1", 1500))
	if st != http.StatusOK {
		t.Fatalf("SESSION_START got %d %s, want 200", st, string(body))
	}

	// 400 UNKNOWN_ACCOUNT at seq=2 does NOT consume seq=2.
	st, body = mgr.HandleRequest(ctx, billPayJSON("S-1", 2, "A-999", 500))
	if st != http.StatusBadRequest || decodeErrorCode(t, body) != model.ErrUnknownAccount {
		t.Fatalf("got %d %s, want 400 UNKNOWN_ACCOUNT", st, string(body))
	}

	// Valid seq=2 arrives afterwards and takes its turn cleanly.
	st, body = mgr.HandleRequest(ctx, simSwapJSON("S-1", 2))
	if st != http.StatusOK {
		t.Fatalf("seq=2 after 400 got %d %s, want 200", st, string(body))
	}
}

func TestOutOfOrderHoldbackReordersCleanly(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenOrder []int64

	mgr := NewManager(func(ctx context.Context, state any, ev *model.Event) (int, []byte, any) {
		mu.Lock()
		seenOrder = append(seenOrder, ev.Seq)
		mu.Unlock()
		return http.StatusOK, ackBody, state
	})

	ctx := context.Background()
	st, _ := mgr.HandleRequest(ctx, sessionStartJSON("S-OOO", 1500))
	if st != http.StatusOK {
		t.Fatalf("start status = %d", st)
	}
	st, _ = mgr.HandleRequest(ctx, simSwapJSON("S-OOO", 2))
	if st != http.StatusOK {
		t.Fatalf("seq=2 status = %d", st)
	}

	// Send seq=4 first, then seq=3 30ms later.
	var wg sync.WaitGroup
	var st3, st4 int

	wg.Add(1)
	go func() {
		defer wg.Done()
		st4, _ = mgr.HandleRequest(ctx, simSwapJSON("S-OOO", 4))
	}()

	time.Sleep(30 * time.Millisecond)
	wg.Add(1)
	go func() {
		defer wg.Done()
		st3, _ = mgr.HandleRequest(ctx, simSwapJSON("S-OOO", 3))
	}()

	wg.Wait()
	if st3 != http.StatusOK || st4 != http.StatusOK {
		t.Fatalf("statuses = (%d, %d), want (200, 200)", st3, st4)
	}

	want := []int64{1, 2, 3, 4}
	mu.Lock()
	defer mu.Unlock()
	if len(seenOrder) != len(want) {
		t.Fatalf("seenOrder = %v, want %v", seenOrder, want)
	}
	for i := range want {
		if seenOrder[i] != want[i] {
			t.Fatalf("seenOrder = %v, want %v", seenOrder, want)
		}
	}
}

func TestGapTimeoutAndStaleSeq(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenOrder []int64

	mgr := NewManager(func(ctx context.Context, state any, ev *model.Event) (int, []byte, any) {
		mu.Lock()
		seenOrder = append(seenOrder, ev.Seq)
		mu.Unlock()
		return http.StatusOK, ackBody, state
	})

	ctx := context.Background()
	mgr.HandleRequest(ctx, sessionStartJSON("S-GAP", 80))

	// seq=2 is dropped; send seq=3 and seq=4 in OOO wave.
	var wg sync.WaitGroup
	var st3, st4 int
	wg.Add(2)
	go func() {
		defer wg.Done()
		st4, _ = mgr.HandleRequest(ctx, simSwapJSON("S-GAP", 4))
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		defer wg.Done()
		st3, _ = mgr.HandleRequest(ctx, simSwapJSON("S-GAP", 3))
	}()
	wg.Wait()

	if st3 != http.StatusOK || st4 != http.StatusOK {
		t.Fatalf("statuses = (%d, %d), want (200, 200)", st3, st4)
	}

	// Late seq=2 arrives -> 409 STALE_SEQ.
	st2, body2 := mgr.HandleRequest(ctx, simSwapJSON("S-GAP", 2))
	if st2 != http.StatusConflict || decodeErrorCode(t, body2) != model.ErrStaleSeq {
		t.Fatalf("late seq=2 got %d %s, want 409 STALE_SEQ", st2, string(body2))
	}

	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(seenOrder) != "[1 3 4]" {
		t.Fatalf("seenOrder = %v, want [1 3 4]", seenOrder)
	}
}

func TestIdempotencyReplayAndPayloadMismatchAnd422Replay(t *testing.T) {
	t.Parallel()

	callCount := 0
	mgr := NewManager(func(ctx context.Context, state any, ev *model.Event) (int, []byte, any) {
		callCount++
		if ev.Type == model.EventRulesUpdate {
			return http.StatusUnprocessableEntity, mustErrorBody(model.ErrCompilationFailed), state
		}
		return http.StatusOK, mustMarshal(map[string]any{"decision": "ACK", "call": callCount}), state
	})

	ctx := context.Background()
	st1, body1 := mgr.HandleRequest(ctx, sessionStartJSON("S-DUP", 1500))
	if st1 != http.StatusOK {
		t.Fatalf("start status = %d", st1)
	}

	// Duplicate seq=1 returns exact original response without invoking processor again.
	st1Dup, body1Dup := mgr.HandleRequest(ctx, sessionStartJSON("S-DUP", 1500))
	if st1Dup != st1 || string(body1Dup) != string(body1) {
		t.Fatalf("duplicate mismatch: got (%d, %s), want (%d, %s)", st1Dup, body1Dup, st1, body1)
	}
	if callCount != 1 {
		t.Fatalf("callCount = %d, want 1", callCount)
	}

	// Duplicate seq=1 with a different received_at still returns exact original response!
	diffRecvAt := []byte(fmt.Sprintf(`{
		"session_id":"S-DUP","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:15:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":1500,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":10000}],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`))
	st1DupRecv, body1DupRecv := mgr.HandleRequest(ctx, diffRecvAt)
	if st1DupRecv != st1 || string(body1DupRecv) != string(body1) {
		t.Fatalf("duplicate with different received_at mismatch: got (%d, %s), want (%d, %s)", st1DupRecv, body1DupRecv, st1, body1)
	}
	if callCount != 1 {
		t.Fatalf("callCount = %d, want 1", callCount)
	}

	// Different payload for seq=1 -> 409 PAYLOAD_MISMATCH.
	stMismatch, bodyMismatch := mgr.HandleRequest(ctx, sessionStartJSON("S-DUP", 1200))
	if stMismatch != http.StatusConflict || decodeErrorCode(t, bodyMismatch) != model.ErrPayloadMismatch {
		t.Fatalf("got %d %s, want 409 PAYLOAD_MISMATCH", stMismatch, string(bodyMismatch))
	}

	// 422 on RULES_UPDATE consumes seq=2 and replays exact 422 on duplicate.
	rulesUpdate := []byte(`{
		"session_id":"S-DUP","seq":2,"type":"RULES_UPDATE",
		"ts":"2026-12-10T22:01:00+06:00","received_at":"2026-12-10T22:01:00+06:00",
		"rules":{"version":"R-2","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
	}`)
	st2, body2 := mgr.HandleRequest(ctx, rulesUpdate)
	if st2 != http.StatusUnprocessableEntity || decodeErrorCode(t, body2) != model.ErrCompilationFailed {
		t.Fatalf("got %d %s, want 422 COMPILATION_FAILED", st2, string(body2))
	}
	st2Dup, body2Dup := mgr.HandleRequest(ctx, rulesUpdate)
	if st2Dup != st2 || string(body2Dup) != string(body2) {
		t.Fatalf("422 duplicate mismatch: got (%d, %s), want (%d, %s)", st2Dup, body2Dup, st2, body2)
	}
	if callCount != 2 {
		t.Fatalf("callCount = %d, want 2", callCount)
	}

	// seq=3 still proceeds cleanly after 422.
	st3, _ := mgr.HandleRequest(ctx, simSwapJSON("S-DUP", 3))
	if st3 != http.StatusOK {
		t.Fatalf("seq=3 after 422 got %d, want 200", st3)
	}
}

func TestConcurrent30GoroutineBurstAndSessionIsolation(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	orders := map[string][]int64{}

	mgr := NewManager(func(ctx context.Context, state any, ev *model.Event) (int, []byte, any) {
		mu.Lock()
		orders[ev.SessionID] = append(orders[ev.SessionID], ev.Seq)
		mu.Unlock()
		return http.StatusOK, ackBody, state
	})

	ctx := context.Background()
	mgr.HandleRequest(ctx, sessionStartJSON("S-A", 1500))
	mgr.HandleRequest(ctx, sessionStartJSON("S-B", 1500))

	const burst = 30
	var wg sync.WaitGroup
	for _, sid := range []string{"S-A", "S-B"} {
		for seq := int64(2); seq <= burst+1; seq++ {
			wg.Add(1)
			go func(sessionID string, s int64) {
				defer wg.Done()
				st, body := mgr.HandleRequest(ctx, simSwapJSON(sessionID, s))
				if st != http.StatusOK {
					t.Errorf("%s seq=%d status=%d body=%s", sessionID, s, st, string(body))
				}
			}(sid, seq)
		}
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	for _, sid := range []string{"S-A", "S-B"} {
		got := orders[sid]
		if len(got) != burst+1 {
			t.Fatalf("%s len=%d, want %d", sid, len(got), burst+1)
		}
		for i, s := range got {
			if s != int64(i+1) {
				t.Fatalf("%s out of order at %d: %v", sid, i, got)
			}
		}
	}
}
