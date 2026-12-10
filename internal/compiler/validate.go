package compiler

import (
	"encoding/json"
	"fmt"
	"math/big"
	"ruet_nightwatch/internal/model"
	"strconv"
	"strings"
)

var validOps = map[string]bool{
	OpEq:          true,
	OpNeq:         true,
	OpGt:          true,
	OpGte:         true,
	OpLt:          true,
	OpLte:         true,
	OpIn:          true,
	OpNotIn:       true,
	OpContainsAny: true,
	OpIsMissing:   true,
}

// ValidateRule validates a CompiledRule's AST structure and enums.
// It never rejects unknown fact names or unlisted f.* windows.
func ValidateRule(r CompiledRule) error {
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("%w: empty rule id", ErrCompilationFailed)
	}
	if err := ValidateOutcome(r.Then); err != nil {
		return err
	}
	if err := ValidateCondition(r.When); err != nil {
		return err
	}
	return nil
}

// ValidateOutcome validates the decision, reason, and freeze invariant.
func ValidateOutcome(o Outcome) error {
	if !model.ValidRuleDecisions[o.Decision] {
		return fmt.Errorf("%w: invalid decision %q", ErrCompilationFailed, o.Decision)
	}
	if !model.ValidRuleReasons[o.Reason] {
		return fmt.Errorf("%w: invalid reason %q", ErrCompilationFailed, o.Reason)
	}
	if o.Freeze && o.Decision != model.DecisionDecline {
		return fmt.Errorf("%w: freeze is only valid on DECLINE rules", ErrCompilationFailed)
	}
	return nil
}

// ValidateCondition validates a Condition node recursively.
// Unknown fact names and unlisted f.* windows are explicitly permitted.
func ValidateCondition(c Condition) error {
	isLeaf := c.Fact != "" || c.Op != "" || c.Value != nil
	hasAll := c.All != nil
	hasAny := c.Any != nil
	hasNot := c.Not != nil

	kinds := 0
	if isLeaf {
		kinds++
	}
	if hasAll {
		kinds++
	}
	if hasAny {
		kinds++
	}
	if hasNot {
		kinds++
	}
	if kinds != 1 {
		return fmt.Errorf("%w: condition must be exactly one of leaf, all, any, or not", ErrCompilationFailed)
	}

	if hasAll {
		for _, child := range c.All {
			if err := ValidateCondition(child); err != nil {
				return err
			}
		}
		return nil
	}
	if hasAny {
		for _, child := range c.Any {
			if err := ValidateCondition(child); err != nil {
				return err
			}
		}
		return nil
	}
	if hasNot {
		return ValidateCondition(*c.Not)
	}

	return validateLeaf(c)
}

func validateLeaf(c Condition) error {
	if strings.TrimSpace(c.Fact) == "" {
		return fmt.Errorf("%w: leaf fact must be non-empty", ErrCompilationFailed)
	}
	if !validOps[c.Op] {
		return fmt.Errorf("%w: invalid operator %q", ErrCompilationFailed, c.Op)
	}

	switch c.Op {
	case OpIsMissing:
		if c.Value != nil {
			return fmt.Errorf("%w: is_missing must have nil value", ErrCompilationFailed)
		}
	case OpGt, OpGte, OpLt, OpLte:
		if !isWholeNumber(c.Value) {
			return fmt.Errorf("%w: operator %s requires a whole integer value, got %T", ErrCompilationFailed, c.Op, c.Value)
		}
	case OpEq, OpNeq:
		if !isScalarValue(c.Value) {
			return fmt.Errorf("%w: operator %s requires a scalar value (int, string, bool), got %T", ErrCompilationFailed, c.Op, c.Value)
		}
	case OpIn, OpNotIn:
		arr, ok := toAnySlice(c.Value)
		if !ok {
			return fmt.Errorf("%w: operator %s requires an array value, got %T", ErrCompilationFailed, c.Op, c.Value)
		}
		for _, elem := range arr {
			if !isScalarValue(elem) {
				return fmt.Errorf("%w: operator %s array elements must be scalars, got %T", ErrCompilationFailed, c.Op, elem)
			}
		}
	case OpContainsAny:
		arr, ok := toAnySlice(c.Value)
		if !ok {
			return fmt.Errorf("%w: operator %s requires a string array value, got %T", ErrCompilationFailed, c.Op, c.Value)
		}
		for _, elem := range arr {
			if _, isStr := elem.(string); !isStr {
				return fmt.Errorf("%w: contains_any elements must be strings, got %T", ErrCompilationFailed, elem)
			}
		}
	}
	return nil
}

func isScalarValue(v any) bool {
	if v == nil {
		return false
	}
	switch v.(type) {
	case string, bool:
		return true
	default:
		return isWholeNumber(v)
	}
}

func isWholeNumber(v any) bool {
	switch n := v.(type) {
	case int, int64, int32:
		return true
	case json.Number:
		return isWholeNumberString(n.String())
	default:
		return false
	}
}

func isWholeNumberString(s string) bool {
	if s == "" || strings.ContainsAny(s, ".eE") {
		return false
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	_, ok := new(big.Int).SetString(s, 10)
	return ok
}

func toAnySlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out, true
	default:
		return nil, false
	}
}
