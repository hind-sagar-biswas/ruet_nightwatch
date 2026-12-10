package compiler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ruet_nightwatch/internal/model"
)

const (
	defaultPrimaryModel  = "gemini-3.5-flash-lite"
	defaultFallbackModel = "gemini-4-hydrogen"
	defaultLLMTimeout    = 4500 * time.Millisecond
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

// Compiler compiles English fraud rules into validated ASTs using an exact-text cache,
// a fast-path deterministic parser, and a batched Gemini Interactions API fallback.
type Compiler struct {
	cache         *ruleCache
	llm           LLMCaller
	primaryModel  string
	fallbackModel string
	llmTimeout    time.Duration
}

// NewCompiler creates a Compiler with the given LLMCaller (may be nil for deterministic-only mode).
func NewCompiler(llmClient LLMCaller) *Compiler {
	return &Compiler{
		cache:         newRuleCache(),
		llm:           llmClient,
		primaryModel:  defaultPrimaryModel,
		fallbackModel: defaultFallbackModel,
		llmTimeout:    defaultLLMTimeout,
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
	var uncached []uncachedRule
	seenUncached := make(map[string]int) // text -> index in uncached

	for i, r := range raw.Rules {
		if strings.TrimSpace(r.Text) == "" {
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
		if _, exists := seenUncached[r.Text]; !exists {
			idx := len(uncached)
			seenUncached[r.Text] = idx
			uncached = append(uncached, uncachedRule{
				Index: idx,
				Text:  r.Text,
			})
		}
	}

	if len(uncached) > 0 {
		if c.llm == nil {
			return CompiledRuleSet{}, fmt.Errorf("%w: no LLM configured for %d uncached rule(s)", ErrCompilationFailed, len(uncached))
		}
		llmCtx, cancel := context.WithTimeout(ctx, c.llmTimeout)
		defer cancel()

		compiledMap, err := c.compileBatchWithLLM(llmCtx, uncached)
		if err != nil {
			return CompiledRuleSet{}, fmt.Errorf("%w: %v", ErrCompilationFailed, err)
		}

		for i, r := range raw.Rules {
			if idx, ok := seenUncached[r.Text]; ok {
				body := compiledMap[idx]
				c.cache.set(r.Text, body)
				bodies[i] = compiledBody{
					When: body.When.clone(),
					Then: body.Then,
					Stop: body.Stop,
				}
			}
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

func (c *Compiler) compileBatchWithLLM(ctx context.Context, items []uncachedRule) (map[int]compiledBody, error) {
	reqBytes, err := json.Marshal(map[string]any{"rules": items})
	if err != nil {
		return nil, err
	}
	input := "Compile these rules into the exact JSON schema:\n" + string(reqBytes)

	rawJSON, err := c.llm.InteractJSON(ctx, c.primaryModel, compilerSystemPrompt, input, compilerBatchSchema, 4096, "minimal")
	if err == nil {
		if parsed, parseErr := parseAndValidateBatch(rawJSON, len(items)); parseErr == nil {
			return parsed, nil
		} else {
			err = parseErr
		}
	}

	// Optional fallback to gemini-4-hydrogen if time remains in the 4.5s budget.
	if c.fallbackModel != "" && c.fallbackModel != c.primaryModel && ctx.Err() == nil {
		rawJSON2, err2 := c.llm.InteractJSON(ctx, c.fallbackModel, compilerSystemPrompt, input, compilerBatchSchema, 4096, "low")
		if err2 == nil {
			if parsed, parseErr := parseAndValidateBatch(rawJSON2, len(items)); parseErr == nil {
				return parsed, nil
			} else {
				return nil, parseErr
			}
		}
		return nil, err2
	}

	return nil, err
}

func parseAndValidateBatch(rawJSON string, expectedCount int) (map[int]compiledBody, error) {
	dec := json.NewDecoder(strings.NewReader(rawJSON))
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

var compilerBatchSchema = map[string]any{
	"type": "object",
	"$defs": map[string]any{
		"Scalar": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "integer"},
				map[string]any{"type": "string"},
				map[string]any{"type": "boolean"},
			},
		},
		"Condition": map[string]any{
			"anyOf": []any{
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"fact": map[string]any{"type": "string"},
						"op": map[string]any{
							"type": "string",
							"enum": []string{"eq", "neq", "gt", "gte", "lt", "lte", "in", "not_in", "contains_any", "is_missing"},
						},
						"value": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "integer"},
								map[string]any{"type": "string"},
								map[string]any{"type": "boolean"},
								map[string]any{
									"type":  "array",
									"items": map[string]any{"$ref": "#/$defs/Scalar"},
								},
							},
						},
					},
					"required": []string{"fact", "op"},
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"all": map[string]any{
							"type":  "array",
							"items": map[string]any{"$ref": "#/$defs/Condition"},
						},
					},
					"required": []string{"all"},
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"any": map[string]any{
							"type":  "array",
							"items": map[string]any{"$ref": "#/$defs/Condition"},
						},
					},
					"required": []string{"any"},
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"not": map[string]any{"$ref": "#/$defs/Condition"},
					},
					"required": []string{"not"},
				},
			},
		},
	},
	"properties": map[string]any{
		"rules": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"index": map[string]any{"type": "integer"},
					"when":  map[string]any{"$ref": "#/$defs/Condition"},
					"then": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"decision": map[string]any{"type": "string", "enum": []string{"APPROVE", "HOLD", "DECLINE"}},
							"reason":   map[string]any{"type": "string", "enum": []string{"ACCOUNT_TAKEOVER", "MULE_ACTIVITY", "SOCIAL_ENGINEERING_SCAM", "CARD_TESTING", "DORMANT_REACTIVATION", "NONE"}},
							"freeze":   map[string]any{"type": "boolean"},
						},
						"required": []string{"decision", "reason", "freeze"},
					},
					"stop": map[string]any{"type": "boolean"},
				},
				"required": []string{"index", "when", "then", "stop"},
			},
		},
	},
	"required": []string{"rules"},
}

const compilerSystemPrompt = `You compile Night Watch English fraud rules into exact JSON ASTs.
Return {"rules": [{"index": <int>, "when": <Condition>, "then": {"decision": ..., "reason": ..., "freeze": <bool>}, "stop": <bool>}]} matching the input indices.

Condition is one of:
- Leaf: {"fact": "<keyword>", "op": "<op>", "value": <val>} (omit "value" for "is_missing")
- {"all": [Condition, ...]}  (empty [] allowed)
- {"any": [Condition, ...]}  (empty [] allowed)
- {"not": Condition}

Operators: eq, neq, gt, gte, lt, lte, in, not_in, contains_any, is_missing.
Rules:
1. Preserve exact literal types: "the number 1" -> 1, "the string \"7000\"" -> "7000".
2. Preserve exact Unicode and case in strings and contains_any arrays.
3. Unknown concepts or unlisted f.* windows MUST still be compiled as a leaf fact (never fail or omit).
4. freeze is true ONLY on DECLINE rules when explicitly stated ("freeze the account"), else false.
5. Known keywords:
   - Event fields: event.type, event.amount, event.account_id, event.customer.id, event.customer.segment, event.customer.age_band, event.customer.account_age_days, event.customer.last_active_days, event.customer.avg_monthly_out, event.customer.home_geo, event.geo, event.device_id, event.rail, event.memo, event.counterparty.account_id, event.counterparty.bank, event.counterparty.name, event.counterparty.first_seen, event.agent_id, event.card_id, event.merchant.id, event.merchant.category, event.merchant.country, event.entry_mode, event.biller_category, event.source, event.source_country, event.success, event.old_device_id, event.new_device_id, event.method, event.beneficiary.account_id, event.beneficiary.bank, event.beneficiary.name, event.ref_seq, event.verdict.
   - Built-in facts: account.balance, txn.hour, txn.geo_is_home, txn.amount_pct_of_monthly_avg, counterparty.is_new, counterparty.first_seen_days, counterparty.confirmed_fraud, counterparty.mins_since_beneficiary_add.
   - Features: f.agents_90m, f.bills_20m, f.card_30m, f.card_cnt_5m, f.card_count_10m, f.card_max_120m, f.card_max_30m, f.card_txn_15m, f.cash_count_60m, f.cash_max_45m, f.cashouts_10m, f.cp_senders_30m, f.cust_amt_60m, f.dev_big_60m, f.dev_fail_30m, f.dev_people_60m, f.devices_60m, f.failed_25m, f.failed_logins_{20|30|45|60}m, f.last_memo, f.last_out_memo, f.last_reset_method, f.mins_since_device_change, f.mins_since_fail, f.mins_since_login, f.mins_since_out, f.mins_since_reset, f.mins_since_sim_swap, f.new_device, f.out_cnt_60m, f.out_count_{10|15|20|25|30}m, f.out_new_sum_90m, f.out_sum_30m_inc, f.out_sum_{15|30|60|90}m, f.payers_60m, f.senders_15m, f.senders_to_cp_60m, f.small_card_10m, f.tr_max_60m.`
