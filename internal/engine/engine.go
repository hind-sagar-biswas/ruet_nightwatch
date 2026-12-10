package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"ruet_nightwatch/internal/compiler"
	"ruet_nightwatch/internal/features"
	"ruet_nightwatch/internal/model"
	"ruet_nightwatch/internal/rules"
)

// RuleCompiler compiles a raw English ruleset into an executable rules.RuleSet.
type RuleCompiler interface {
	Compile(ctx context.Context, raw model.RawRuleSet) (*rules.RuleSet, error)
}

// CompilerAdapter adapts *compiler.Compiler to RuleCompiler.
type CompilerAdapter struct {
	Compiler *compiler.Compiler
}

// Compile compiles raw using the underlying compiler and converts AST types into rules.RuleSet.
func (a CompilerAdapter) Compile(ctx context.Context, raw model.RawRuleSet) (*rules.RuleSet, error) {
	compiled, err := a.Compiler.CompileRuleSet(ctx, raw)
	if err != nil {
		return nil, err
	}
	out := &rules.RuleSet{
		Version: compiled.Version,
		Default: compiled.Default,
		Rules:   make([]rules.Rule, len(compiled.Rules)),
	}
	for i, r := range compiled.Rules {
		out.Rules[i] = rules.Rule{
			ID:       r.ID,
			Priority: r.Priority,
			Enabled:  r.Enabled,
			When:     convertCondition(r.When),
			Then: rules.Outcome{
				Decision: r.Then.Decision,
				Reason:   r.Then.Reason,
				Freeze:   r.Then.Freeze,
			},
			Stop: r.Stop,
		}
	}
	return out, nil
}

func convertCondition(c compiler.Condition) rules.Condition {
	out := rules.Condition{
		Fact:  c.Fact,
		Op:    c.Op,
		Value: c.Value,
	}
	if c.All != nil {
		out.All = make([]rules.Condition, len(c.All))
		for i, ch := range c.All {
			out.All[i] = convertCondition(ch)
		}
	}
	if c.Any != nil {
		out.Any = make([]rules.Condition, len(c.Any))
		for i, ch := range c.Any {
			out.Any[i] = convertCondition(ch)
		}
	}
	if c.Not != nil {
		n := convertCondition(*c.Not)
		out.Not = &n
	}
	return out
}

// HoldRecord tracks an unresolved HOLD reservation on an account.
type HoldRecord struct {
	AccountID             string
	Amount                int64
	IsInternalTransfer    bool
	CounterpartyAccountID string
}

// NightState holds all isolated per-session banking and history state.
type NightState struct {
	Config             *model.SessionConfig
	Balances           map[string]int64
	Frozen             map[string]bool
	RuleSet            *rules.RuleSet
	History            []*model.Event
	HoldCountByHour    map[string]int64
	OpenHolds          map[int64]*HoldRecord
	ProcessedTransfers map[int64]string
	ConfirmedFraud     map[string]bool
}

// Engine executes Night Watch events sequentially for each session.
type Engine struct {
	compiler RuleCompiler
}

// New constructs an Engine using the given RuleCompiler.
func New(rc RuleCompiler) *Engine {
	return &Engine{compiler: rc}
}

var ackBody = mustMarshal(model.DecisionResponse{
	Decision:     model.DecisionAck,
	ReasonCodes:  []string{model.ReasonNone},
	MatchedRules: []string{},
	Actions:      []model.Action{},
})

var compilationFailedBody = mustMarshal(struct {
	Error string `json:"error"`
}{Error: model.ErrCompilationFailed})

// ProcessEvent matches session.EventProcessor and executes one validated, in-order event.
func (e *Engine) ProcessEvent(ctx context.Context, rawState any, ev *model.Event) (int, []byte, any) {
	var state *NightState
	if rawState != nil {
		state = rawState.(*NightState)
	}

	if !model.IsMoneyEvent(ev.Type) {
		return e.processNonMoney(ctx, state, ev)
	}

	return e.processMoney(state, ev)
}

func (e *Engine) processNonMoney(ctx context.Context, state *NightState, ev *model.Event) (int, []byte, any) {
	switch ev.Type {
	case model.EventSessionStart:
		balances := make(map[string]int64, len(ev.Config.Accounts))
		for _, a := range ev.Config.Accounts {
			balances[a.AccountID] = a.Balance
		}
		state = &NightState{
			Config:   ev.Config,
			Balances: balances,
			Frozen:   make(map[string]bool),
			RuleSet: &rules.RuleSet{
				Version: ev.Config.Rules.Version,
				Default: ev.Config.Rules.Default,
				Rules:   nil,
			},
			History:            []*model.Event{ev},
			HoldCountByHour:    make(map[string]int64),
			OpenHolds:          make(map[int64]*HoldRecord),
			ProcessedTransfers: make(map[int64]string),
			ConfirmedFraud:     make(map[string]bool),
		}
		if e.compiler == nil {
			return http.StatusUnprocessableEntity, compilationFailedBody, state
		}
		compiled, err := e.compiler.Compile(ctx, ev.Config.Rules)
		if err != nil {
			log.Printf("compilation failed on %s session=%s seq=%d: %v", ev.Type, ev.SessionID, ev.Seq, err)
			return http.StatusUnprocessableEntity, compilationFailedBody, state
		}
		state.RuleSet = compiled
		return http.StatusOK, ackBody, state

	case model.EventRulesUpdate:
		state.History = append(state.History, ev)
		if e.compiler == nil {
			return http.StatusUnprocessableEntity, compilationFailedBody, state
		}
		compiled, err := e.compiler.Compile(ctx, *ev.Rules)
		if err != nil {
			log.Printf("compilation failed on %s session=%s seq=%d: %v", ev.Type, ev.SessionID, ev.Seq, err)
			return http.StatusUnprocessableEntity, compilationFailedBody, state
		}
		state.RuleSet = compiled
		return http.StatusOK, ackBody, state

	case model.EventAnalystVerdict:
		state.History = append(state.History, ev)
		if hold, open := state.OpenHolds[ev.RefSeq]; open {
			delete(state.OpenHolds, ev.RefSeq)
			switch ev.Verdict {
			case "FRAUD":
				state.Balances[hold.AccountID] += hold.Amount
			case "LEGIT":
				if hold.IsInternalTransfer {
					state.Balances[hold.CounterpartyAccountID] += hold.Amount
				}
			}
		}
		if ev.Verdict == "FRAUD" {
			if payee, ok := state.ProcessedTransfers[ev.RefSeq]; ok {
				state.ConfirmedFraud[payee] = true
			}
		}
		return http.StatusOK, ackBody, state

	default:
		state.History = append(state.History, ev)
		return http.StatusOK, ackBody, state
	}
}

func (e *Engine) processMoney(state *NightState, ev *model.Event) (int, []byte, any) {
	// Record transfer payee and event history at the end regardless of decision.
	defer func() {
		if ev.Type == model.EventTransfer && ev.Counterparty != nil {
			state.ProcessedTransfers[ev.Seq] = ev.Counterparty.AccountID
		}
		state.History = append(state.History, ev)
	}()

	// Step 1: Money coming in (credited even if account is frozen).
	if model.IsMoneyIn(ev.Type) {
		state.Balances[ev.AccountID] += ev.Amount
		bal := state.Balances[ev.AccountID]
		resp := model.DecisionResponse{
			Decision:     model.DecisionApprove,
			ReasonCodes:  []string{model.ReasonNone},
			MatchedRules: []string{},
			Actions:      []model.Action{},
			BalanceAfter: &bal,
			Explanation:  fmt.Sprintf("APPROVE %s of %d Taka credited to %s.", ev.Type, ev.Amount, ev.AccountID),
		}
		return http.StatusOK, mustMarshal(resp), state
	}

	// Step 2: Frozen account.
	if state.Frozen[ev.AccountID] {
		bal := state.Balances[ev.AccountID]
		resp := model.DecisionResponse{
			Decision:     model.DecisionDecline,
			ReasonCodes:  []string{model.ReasonAccountFrozen},
			MatchedRules: []string{},
			Actions:      []model.Action{},
			BalanceAfter: &bal,
			Explanation:  fmt.Sprintf("DECLINE %s: account %s is frozen.", ev.Type, ev.AccountID),
		}
		return http.StatusOK, mustMarshal(resp), state
	}

	// Step 3: Insufficient funds.
	avail := state.Balances[ev.AccountID]
	if avail < ev.Amount {
		resp := model.DecisionResponse{
			Decision:     model.DecisionDecline,
			ReasonCodes:  []string{model.ReasonInsufficientFunds},
			MatchedRules: []string{},
			Actions:      []model.Action{},
			BalanceAfter: &avail,
			Explanation:  fmt.Sprintf("DECLINE %s: available balance %d is lower than amount %d.", ev.Type, avail, ev.Amount),
		}
		return http.StatusOK, mustMarshal(resp), state
	}

	// Step 4: Rule engine.
	lookupCtx := features.LookupContext{
		Event:          ev,
		History:        state.History,
		AccountBalance: avail,
		ConfirmedFraud: state.ConfirmedFraud,
	}

	var referenced []string
	var sortedRules []rules.Rule
	defaultOutcome := model.RuleDefault{Decision: model.DecisionApprove, Reason: model.ReasonNone}
	if state.RuleSet != nil {
		referenced = state.RuleSet.ReferencedFacts()
		sortedRules = state.RuleSet.EnabledSorted()
		defaultOutcome = state.RuleSet.Default
	}

	respFacts := features.ComputeResponseFacts(lookupCtx, referenced)

	matchedIDs := []string{}
	var matchedRules []rules.Rule
	for _, r := range sortedRules {
		matched := rules.EvalCondition(r.When, func(name string) (any, bool) {
			return features.ResolveFact(lookupCtx, name)
		})
		if matched {
			matchedIDs = append(matchedIDs, r.ID)
			matchedRules = append(matchedRules, r)
			if r.Stop {
				break
			}
		}
	}

	var decision string
	var reasonCodes []string
	var freezeTriggered bool

	if len(matchedRules) == 0 {
		decision = defaultOutcome.Decision
		reasonCodes = []string{defaultOutcome.Reason}
	} else {
		decision, reasonCodes, freezeTriggered = resolveMatchedOutcomes(matchedRules)
	}

	// Step 5: Hold capacity (Dhaka clock hour).
	capacityExceeded := false
	if decision == model.DecisionHold {
		hourKey := ev.TS.In(model.DhakaLoc).Format("2006-01-02T15")
		if state.HoldCountByHour[hourKey] >= state.Config.HoldCapacityPerHour {
			decision = model.DecisionApprove
			reasonCodes = []string{model.ReasonHoldCapacityExceeded}
			capacityExceeded = true
		} else {
			state.HoldCountByHour[hourKey]++
		}
	}

	// Step 6: Freeze.
	actions := []model.Action{}
	if decision == model.DecisionDecline && freezeTriggered {
		actions = []model.Action{{Type: "FREEZE", AccountID: ev.AccountID}}
		state.Frozen[ev.AccountID] = true
	}

	// Step 7: Apply ledger mutation and build response.
	switch decision {
	case model.DecisionApprove:
		state.Balances[ev.AccountID] -= ev.Amount
		if ev.Type == model.EventTransfer && ev.Rail == "INTERNAL" && ev.Counterparty != nil {
			state.Balances[ev.Counterparty.AccountID] += ev.Amount
		}
	case model.DecisionHold:
		state.Balances[ev.AccountID] -= ev.Amount
		hr := &HoldRecord{
			AccountID: ev.AccountID,
			Amount:    ev.Amount,
		}
		if ev.Type == model.EventTransfer && ev.Rail == "INTERNAL" && ev.Counterparty != nil {
			hr.IsInternalTransfer = true
			hr.CounterpartyAccountID = ev.Counterparty.AccountID
		}
		state.OpenHolds[ev.Seq] = hr
	case model.DecisionDecline:
		// No balance change.
	}

	balAfter := state.Balances[ev.AccountID]
	resp := model.DecisionResponse{
		Decision:     decision,
		ReasonCodes:  reasonCodes,
		MatchedRules: matchedIDs,
		Actions:      actions,
		BalanceAfter: &balAfter,
		Facts:        &respFacts,
		Explanation:  buildExplanation(decision, matchedIDs, reasonCodes, capacityExceeded, freezeTriggered, respFacts),
	}
	return http.StatusOK, mustMarshal(resp), state
}

func resolveMatchedOutcomes(matched []rules.Rule) (decision string, reasons []string, freeze bool) {
	bestRank := 0
	for _, r := range matched {
		rank := decisionRank(r.Then.Decision)
		if rank > bestRank {
			bestRank = rank
			decision = r.Then.Decision
		}
	}

	seenReason := make(map[string]bool)
	var nonNoneReasons []string
	for _, r := range matched {
		if r.Then.Decision != decision {
			continue
		}
		if r.Then.Decision == model.DecisionDecline && r.Then.Freeze {
			freeze = true
		}
		if r.Then.Reason != "" && r.Then.Reason != model.ReasonNone && !seenReason[r.Then.Reason] {
			seenReason[r.Then.Reason] = true
			nonNoneReasons = append(nonNoneReasons, r.Then.Reason)
		}
	}

	if len(nonNoneReasons) > 0 {
		reasons = nonNoneReasons
	} else {
		reasons = []string{model.ReasonNone}
	}
	return decision, reasons, freeze
}

func decisionRank(d string) int {
	switch d {
	case model.DecisionApprove:
		return 1
	case model.DecisionHold:
		return 2
	case model.DecisionDecline:
		return 3
	default:
		return 0
	}
}

func buildExplanation(decision string, matchedIDs, reasonCodes []string, capacityExceeded, freeze bool, facts map[string]any) string {
	var b strings.Builder
	b.WriteString(decision)
	if len(matchedIDs) > 0 {
		b.WriteString(" by ")
		b.WriteString(strings.Join(matchedIDs, ", "))
	} else {
		b.WriteString(" by default")
	}
	b.WriteString(" (")
	b.WriteString(strings.Join(reasonCodes, ", "))
	b.WriteString(")")
	if capacityExceeded {
		b.WriteString(" [hold capacity exceeded]")
	}
	if freeze {
		b.WriteString(" [account frozen]")
	}
	if len(facts) > 0 {
		keys := make([]string, 0, len(facts))
		for k := range facts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("; facts: ")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(fmt.Sprintf("%s=%v", k, facts[k]))
		}
	}
	b.WriteString(".")
	return b.String()
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
