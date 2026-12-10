package compiler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"ruet_nightwatch/internal/model"
)

const (
	defaultPrimaryModel  = "gemini-3.5-flash-lite"
	defaultFallbackModel = "gemini-3.1-flash-lite"
	defaultLLMTimeout    = 5500 * time.Millisecond
	primaryAttemptBudget = 3500 * time.Millisecond
	maxParallelBatches   = 4
)

// LLMCaller is the minimal interface required from the Gemini Interactions API client.
type LLMCaller interface {
	InteractJSON(
		ctx context.Context,
		modelOverride string,
		systemInstruction string,
		input string,
		schema any,
		maxOutputTokens int,
		thinkingLevel string,
	) (string, error)
}

type flightCall struct {
	done chan struct{}
	body compiledBody
	err  error
}

// Compiler compiles English fraud rules into validated ASTs using an exact-text cache,
// a fast-path deterministic parser, in-flight deduplication, and parallel Gemini Interactions calls.
type Compiler struct {
	cache         *ruleCache
	llm           LLMCaller
	primaryModel  string
	fallbackModel string
	llmTimeout    time.Duration

	flightMu sync.Mutex
	inFlight map[string]*flightCall
}

// NewCompiler creates a Compiler with the given LLMCaller (may be nil for deterministic-only mode).
func NewCompiler(llmClient LLMCaller) *Compiler {
	return &Compiler{
		cache:         newRuleCache(),
		llm:           llmClient,
		primaryModel:  defaultPrimaryModel,
		fallbackModel: defaultFallbackModel,
		llmTimeout:    defaultLLMTimeout,
		inFlight:      make(map[string]*flightCall),
	}
}

type uncachedRule struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

type llmBatchResponse struct {
	Rules []llmCompiledItem `json:"rules"`
}

type llmCompiledItem struct {
	Index int       `json:"index"`
	When  Condition `json:"when"`
	Then  Outcome   `json:"then"`
	Stop  bool      `json:"stop"`
}

// CompileRuleSet compiles every rule in raw into a validated CompiledRuleSet.
// Returns ErrCompilationFailed if any rule cannot be compiled or fails AST validation.
func (c *Compiler) CompileRuleSet(ctx context.Context, raw model.RawRuleSet) (CompiledRuleSet, error) {
	bodies := make([]compiledBody, len(raw.Rules))
	type waitEntry struct {
		ruleIdx int
		call    *flightCall
	}

	var waits []waitEntry
	var ownedTexts []string
	var ownedCalls []*flightCall
	seenLocal := make(map[string]*flightCall)

	for i, r := range raw.Rules {
		if strings.TrimSpace(r.Text) == "" {
			c.failFlights(ownedTexts, ownedCalls, fmt.Errorf("%w: rule %q has empty text", ErrCompilationFailed, r.ID))
			return CompiledRuleSet{}, fmt.Errorf("%w: rule %q has empty text", ErrCompilationFailed, r.ID)
		}
		if body, ok := c.cache.get(r.Text); ok {
			bodies[i] = body
			continue
		}
		if body, ok := parseRuleDeterministic(r.Text); ok {
			c.cache.set(r.Text, body)
			bodies[i] = body
			continue
		}
		if call, ok := seenLocal[r.Text]; ok {
			waits = append(waits, waitEntry{ruleIdx: i, call: call})
			continue
		}

		c.flightMu.Lock()
		// Re-check cache inside lock in case an earlier flight just finished.
		if body, ok := c.cache.get(r.Text); ok {
			c.flightMu.Unlock()
			bodies[i] = body
			continue
		}
		if existing, ok := c.inFlight[r.Text]; ok {
			c.flightMu.Unlock()
			seenLocal[r.Text] = existing
			waits = append(waits, waitEntry{ruleIdx: i, call: existing})
			continue
		}
		call := &flightCall{done: make(chan struct{})}
		c.inFlight[r.Text] = call
		c.flightMu.Unlock()

		seenLocal[r.Text] = call
		ownedTexts = append(ownedTexts, r.Text)
		ownedCalls = append(ownedCalls, call)
		waits = append(waits, waitEntry{ruleIdx: i, call: call})
	}

	if len(ownedTexts) > 0 {
		if c.llm == nil {
			err := fmt.Errorf("%w: no LLM configured for %d uncached rule(s)", ErrCompilationFailed, len(ownedTexts))
			c.failFlights(ownedTexts, ownedCalls, err)
			return CompiledRuleSet{}, err
		}

		llmCtx, cancel := context.WithTimeout(ctx, c.llmTimeout)
		compiledBodies, err := c.compileParallelChunks(llmCtx, ownedTexts)
		cancel()

		if err != nil {
			wrapped := fmt.Errorf("%w: %v", ErrCompilationFailed, err)
			c.failFlights(ownedTexts, ownedCalls, wrapped)
			return CompiledRuleSet{}, wrapped
		}

		for idx, text := range ownedTexts {
			body := compiledBodies[idx]
			c.cache.set(text, body)
			c.finishFlight(text, ownedCalls[idx], body, nil)
		}
	}

	// Wait for any shared in-flight rules (including ones started by concurrent requests).
	for _, w := range waits {
		select {
		case <-w.call.done:
		case <-ctx.Done():
			return CompiledRuleSet{}, fmt.Errorf("%w: %v", ErrCompilationFailed, ctx.Err())
		}
		if w.call.err != nil {
			return CompiledRuleSet{}, w.call.err
		}
		bodies[w.ruleIdx] = compiledBody{
			When: w.call.body.When.clone(),
			Then: w.call.body.Then,
			Stop: w.call.body.Stop,
		}
	}

	out := CompiledRuleSet{
		Version: raw.Version,
		Default: raw.Default,
		Rules:   make([]CompiledRule, len(raw.Rules)),
	}
	for i, r := range raw.Rules {
		cr := CompiledRule{
			ID:       r.ID,
			Priority: r.Priority,
			Enabled:  r.Enabled,
			When:     bodies[i].When,
			Then:     bodies[i].Then,
			Stop:     bodies[i].Stop,
		}
		if err := ValidateRule(cr); err != nil {
			return CompiledRuleSet{}, err
		}
		out.Rules[i] = cr
	}
	return out, nil
}

func (c *Compiler) failFlights(texts []string, calls []*flightCall, err error) {
	for i, text := range texts {
		c.finishFlight(text, calls[i], compiledBody{}, err)
	}
}

func (c *Compiler) finishFlight(text string, call *flightCall, body compiledBody, err error) {
	call.body = body
	call.err = err
	c.flightMu.Lock()
	if cur, ok := c.inFlight[text]; ok && cur == call {
		delete(c.inFlight, text)
	}
	c.flightMu.Unlock()
	close(call.done)
}

func (c *Compiler) compileParallelChunks(ctx context.Context, texts []string) ([]compiledBody, error) {
	n := len(texts)
	results := make([]compiledBody, n)
	if n == 1 {
		resMap, err := c.compileBatchWithLLM(ctx, []uncachedRule{{Index: 0, Text: texts[0]}})
		if err != nil {
			return nil, err
		}
		results[0] = resMap[0]
		return results, nil
	}

	workers := min(n, maxParallelBatches)
	chunkSize := (n + workers - 1) / workers

	type chunkJob struct {
		start int
		items []uncachedRule
	}
	var jobs []chunkJob
	for start := 0; start < n; start += chunkSize {
		end := min(start+chunkSize, n)
		items := make([]uncachedRule, 0, end-start)
		for j := start; j < end; j++ {
			items = append(items, uncachedRule{Index: j - start, Text: texts[j]})
		}
		jobs = append(jobs, chunkJob{start: start, items: items})
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(jobs))
	for _, job := range jobs {
		wg.Add(1)
		go func(j chunkJob) {
			defer wg.Done()
			resMap, err := c.compileBatchWithLLM(ctx, j.items)
			if err != nil {
				errCh <- err
				return
			}
			for localIdx, body := range resMap {
				results[j.start+localIdx] = body
			}
		}(job)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (c *Compiler) compileBatchWithLLM(ctx context.Context, items []uncachedRule) (map[int]compiledBody, error) {
	reqBytes, err := json.Marshal(map[string]any{"rules": items})
	if err != nil {
		return nil, err
	}
	input := "Compile these rules into JSON:\n" + string(reqBytes)

	// Give the primary fast model a bounded sub-budget so fallback still has time if needed.
	primaryCtx := ctx
	var primaryCancel context.CancelFunc
	if c.fallbackModel != "" && c.fallbackModel != c.primaryModel {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > primaryAttemptBudget+500*time.Millisecond {
			primaryCtx, primaryCancel = context.WithTimeout(ctx, primaryAttemptBudget)
		}
	}

	rawJSON, err := c.llm.InteractJSON(primaryCtx, c.primaryModel, compilerSystemPrompt, input, nil, 2048, "minimal")
	if primaryCancel != nil {
		primaryCancel()
	}
	if err == nil {
		if parsed, parseErr := parseAndValidateBatch(rawJSON, len(items)); parseErr == nil {
			return parsed, nil
		} else {
			err = parseErr
		}
	}

	// Fallback to gemini-3.6-flash (minimal thinking) if time remains in the budget.
	if c.fallbackModel != "" && c.fallbackModel != c.primaryModel && ctx.Err() == nil {
		rawJSON2, err2 := c.llm.InteractJSON(ctx, c.fallbackModel, compilerSystemPrompt, input, nil, 2048, "minimal")
		if err2 == nil {
			if parsed, parseErr := parseAndValidateBatch(rawJSON2, len(items)); parseErr == nil {
				return parsed, nil
			} else {
				return nil, fmt.Errorf("primary (%v); fallback (%v)", err, parseErr)
			}
		}
		return nil, fmt.Errorf("primary (%v); fallback (%v)", err, err2)
	}

	return nil, err
}

func parseAndValidateBatch(rawJSON string, expectedCount int) (map[int]compiledBody, error) {
	cleaned := strings.TrimSpace(rawJSON)
	if strings.HasPrefix(cleaned, "```") {
		if idx := strings.IndexByte(cleaned, '\n'); idx >= 0 {
			cleaned = cleaned[idx+1:]
		}
		cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	dec := json.NewDecoder(strings.NewReader(cleaned))
	dec.UseNumber()

	var resp llmBatchResponse
	if err := dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode llm json: %w", err)
	}

	result := make(map[int]compiledBody, expectedCount)
	for _, item := range resp.Rules {
		if item.Index < 0 || item.Index >= expectedCount {
			return nil, fmt.Errorf("unexpected rule index %d", item.Index)
		}
		normWhen := normalizeConditionValues(item.When)
		if err := ValidateCondition(normWhen); err != nil {
			return nil, fmt.Errorf("rule %d invalid condition: %w", item.Index, err)
		}
		if err := ValidateOutcome(item.Then); err != nil {
			return nil, fmt.Errorf("rule %d invalid outcome: %w", item.Index, err)
		}
		result[item.Index] = compiledBody{
			When: normWhen,
			Then: item.Then,
			Stop: item.Stop,
		}
	}

	if len(result) != expectedCount {
		return nil, fmt.Errorf("expected %d compiled rules, got %d", expectedCount, len(result))
	}
	return result, nil
}

func normalizeConditionValues(c Condition) Condition {
	if c.All != nil {
		out := make([]Condition, len(c.All))
		for i, ch := range c.All {
			out[i] = normalizeConditionValues(ch)
		}
		c.All = out
		return c
	}
	if c.Any != nil {
		out := make([]Condition, len(c.Any))
		for i, ch := range c.Any {
			out[i] = normalizeConditionValues(ch)
		}
		c.Any = out
		return c
	}
	if c.Not != nil {
		n := normalizeConditionValues(*c.Not)
		c.Not = &n
		return c
	}
	c.Value = normalizeValue(c.Value)
	return c
}

func normalizeValue(v any) any {
	switch val := v.(type) {
	case json.Number:
		if n, err := val.Int64(); err == nil {
			return n
		}
		return val
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = normalizeValue(item)
		}
		return out
	default:
		return v
	}
}

const compilerSystemPrompt = `Compile Night Watch English fraud rules into JSON.
Output ONLY raw JSON:
{"rules":[{"index":0,"when":<Condition>,"then":{"decision":"APPROVE|HOLD|DECLINE","reason":"ACCOUNT_TAKEOVER|MULE_ACTIVITY|SOCIAL_ENGINEERING_SCAM|CARD_TESTING|DORMANT_REACTIVATION|NONE","freeze":false},"stop":true}]}

Condition (pick one):
- {"fact":"<keyword>","op":"eq|neq|gt|gte|lt|lte|in|not_in|contains_any|is_missing","value":<val>} (omit "value" for "is_missing")
- {"all":[...]} | {"any":[...]} | {"not":<Condition>}

Rules:
1. Exact types: "the number 1"->1, "the string \"7000\""->"7000". Keep exact case & Unicode in strings/contains_any.
2. Unknown concepts or unlisted f.* windows MUST still compile as a leaf fact (never fail).
3. freeze=true ONLY on DECLINE when "freeze the account" is stated, else false.
4. Boundaries: "at least X"/"X or more"->gte; "no more than X"/"X or less"->lte; "more than X"->gt; "less than X"->lt.
5. "is missing or null"->is_missing; "it is not the case that X"->{"not":X}; empty lists->[].
6. Enums: segment(STUDENT|SALARIED|BUSINESS|ELDERLY|EXPAT_FAMILY|GENERAL), age_band(18-25|26-35|36-45|46-59|60+), rail(NPSB|BEFTN|RTGS|INTERNAL), entry_mode(ONLINE|POS), verdict(FRAUD|LEGIT).
7. Keywords:
   - Event: event.type, event.amount, event.account_id, event.customer.id, event.customer.segment, event.customer.age_band, event.customer.account_age_days, event.customer.last_active_days, event.customer.avg_monthly_out, event.customer.home_geo, event.geo, event.device_id, event.rail, event.memo, event.counterparty.account_id, event.counterparty.bank, event.counterparty.name, event.counterparty.first_seen, event.agent_id, event.card_id, event.merchant.id, event.merchant.category, event.merchant.country, event.entry_mode, event.biller_category, event.source, event.source_country, event.success, event.old_device_id, event.new_device_id, event.method, event.beneficiary.account_id, event.beneficiary.bank, event.beneficiary.name, event.ref_seq, event.verdict.
   - Built-in: account.balance, txn.hour, txn.geo_is_home, txn.amount_pct_of_monthly_avg, counterparty.is_new, counterparty.first_seen_days, counterparty.confirmed_fraud, counterparty.mins_since_beneficiary_add.
   - Features: f.agents_90m, f.bills_20m, f.card_30m, f.card_cnt_5m, f.card_count_10m, f.card_max_120m, f.card_max_30m, f.card_txn_15m, f.cash_count_60m, f.cash_max_45m, f.cashouts_10m, f.cp_senders_30m, f.cust_amt_60m, f.dev_big_60m, f.dev_fail_30m, f.dev_people_60m, f.devices_60m, f.failed_25m, f.failed_logins_{20|30|45|60}m, f.last_memo, f.last_out_memo, f.last_reset_method, f.mins_since_device_change, f.mins_since_fail, f.mins_since_login, f.mins_since_out, f.mins_since_reset, f.mins_since_sim_swap, f.new_device, f.out_cnt_60m, f.out_count_{10|15|20|25|30}m, f.out_new_sum_90m, f.out_sum_30m_inc, f.out_sum_{15|30|60|90}m, f.payers_60m, f.senders_15m, f.senders_to_cp_60m, f.small_card_10m, f.tr_max_60m.`
