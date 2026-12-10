package compiler

import (
	"encoding/json"
	"errors"
	"ruet_nightwatch/internal/model"
)

// ErrCompilationFailed is returned when a ruleset cannot be compiled into a valid AST.
var ErrCompilationFailed = errors.New("rule compilation failed")

// Valid condition operators defined in Night Watch Rule Language §1.4.
const (
	OpEq          = "eq"
	OpNeq         = "neq"
	OpGt          = "gt"
	OpGte         = "gte"
	OpLt          = "lt"
	OpLte         = "lte"
	OpIn          = "in"
	OpNotIn       = "not_in"
	OpContainsAny = "contains_any"
	OpIsMissing   = "is_missing"
)

// Condition represents a node in the compiled rule condition AST.
type Condition struct {
	// Leaf fields
	Fact  string `json:"fact,omitempty"`
	Op    string `json:"op,omitempty"`    // eq, neq, gt, gte, lt, lte, in, not_in, contains_any, is_missing
	Value any    `json:"value,omitempty"` // json.Number / int64, string, bool, or []any (nil for is_missing)
	// Combinator fields (mutually exclusive with leaf)
	All []Condition `json:"all,omitempty"`
	Any []Condition `json:"any,omitempty"`
	Not *Condition  `json:"not,omitempty"`
}

// Outcome represents the action taken when a rule matches.
type Outcome struct {
	Decision string `json:"decision"` // APPROVE | HOLD | DECLINE
	Reason   string `json:"reason"`   // ACCOUNT_TAKEOVER | MULE_ACTIVITY | SOCIAL_ENGINEERING_SCAM | CARD_TESTING | DORMANT_REACTIVATION | NONE
	Freeze   bool   `json:"freeze"`
}

// CompiledRule is a compiled rule ready for evaluation.
type CompiledRule struct {
	ID       string    `json:"id"`
	Priority int64     `json:"priority"`
	Enabled  bool      `json:"enabled"`
	When     Condition `json:"when"`
	Then     Outcome   `json:"then"`
	Stop     bool      `json:"stop"`
}

// CompiledRuleSet is a compiled ruleset with its version, default outcome, and rules.
type CompiledRuleSet struct {
	Version string            `json:"version"`
	Default model.RuleDefault `json:"default"`
	Rules   []CompiledRule    `json:"rules"`
}

// compiledBody is the cacheable portion of a compiled rule (derived solely from rule.Text).
type compiledBody struct {
	When Condition `json:"when"`
	Then Outcome   `json:"then"`
	Stop bool      `json:"stop"`
}

func (c Condition) clone() Condition {
	out := Condition{
		Fact: c.Fact,
		Op:   c.Op,
	}
	switch v := c.Value.(type) {
	case []any:
		cp := make([]any, len(v))
		copy(cp, v)
		out.Value = cp
	case json.Number:
		out.Value = v
	default:
		out.Value = v
	}
	if c.All != nil {
		out.All = make([]Condition, len(c.All))
		for i, ch := range c.All {
			out.All[i] = ch.clone()
		}
	}
	if c.Any != nil {
		out.Any = make([]Condition, len(c.Any))
		for i, ch := range c.Any {
			out.Any[i] = ch.clone()
		}
	}
	if c.Not != nil {
		n := c.Not.clone()
		out.Not = &n
	}
	return out
}
