package rules

import (
	"encoding/json"
	"math/big"
	"reflect"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// FactLookup resolves a fact keyword to (value, present).
type FactLookup func(name string) (any, bool)

// EvalCondition evaluates a rule Condition using strict Rule Language §1.3–1.4 semantics.
func EvalCondition(cond Condition, lookup FactLookup) bool {
	if cond.Not != nil {
		return !EvalCondition(*cond.Not, lookup)
	}
	if cond.All != nil {
		for _, child := range cond.All {
			if !EvalCondition(child, lookup) {
				return false
			}
		}
		return true
	}
	if cond.Any != nil {
		for _, child := range cond.Any {
			if EvalCondition(child, lookup) {
				return true
			}
		}
		return false
	}
	if cond.Fact == "" || cond.Op == "" {
		return false
	}

	val, present := lookup(cond.Fact)
	isMissing := !present || val == nil

	if cond.Op == "is_missing" {
		return isMissing
	}
	if isMissing {
		return false
	}

	switch cond.Op {
	case "eq":
		if cond.Value == nil {
			return false
		}
		eq, sameType := strictEqual(val, cond.Value)
		return sameType && eq

	case "neq":
		if cond.Value == nil {
			return false
		}
		eq, sameType := strictEqual(val, cond.Value)
		return sameType && !eq

	case "gt", "gte", "lt", "lte":
		a, okA := toBigInt(val)
		b, okB := toBigInt(cond.Value)
		if !okA || !okB {
			return false
		}
		cmp := a.Cmp(b)
		switch cond.Op {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		case "lte":
			return cmp <= 0
		}

	case "in", "not_in":
		elems, ok := toAnySlice(cond.Value)
		if !ok {
			return false
		}
		// Fact must be a primitive scalar (bool, string, or whole integer).
		if !isScalar(val) {
			return false
		}
		matched := false
		for _, elem := range elems {
			eq, sameType := strictEqual(val, elem)
			if sameType && eq {
				matched = true
				break
			}
		}
		if cond.Op == "in" {
			return matched
		}
		return !matched

	case "contains_any":
		s, ok := val.(string)
		if !ok {
			return false
		}
		elems, ok := toAnySlice(cond.Value)
		if !ok {
			return false
		}
		normFact := normalizeText(s)
		for _, elem := range elems {
			sub, ok := elem.(string)
			if !ok {
				continue
			}
			if strings.Contains(normFact, normalizeText(sub)) {
				return true
			}
		}
		return false
	}

	return false
}

func normalizeText(s string) string {
	return strings.ToLower(norm.NFC.String(s))
}

func isScalar(v any) bool {
	switch v.(type) {
	case bool, string:
		return true
	default:
		_, ok := toBigInt(v)
		return ok
	}
}

// strictEqual checks whether a and b have the same JSON type and equal value.
func strictEqual(a, b any) (equal bool, sameType bool) {
	if a == nil || b == nil {
		return false, false
	}
	if ba, okA := a.(bool); okA {
		if bb, okB := b.(bool); okB {
			return ba == bb, true
		}
		return false, false
	}
	if sa, okA := a.(string); okA {
		if sb, okB := b.(string); okB {
			return sa == sb, true
		}
		return false, false
	}
	if ia, okA := toBigInt(a); okA {
		if ib, okB := toBigInt(b); okB {
			return ia.Cmp(ib) == 0, true
		}
		return false, false
	}
	return false, false
}

func toBigInt(v any) (*big.Int, bool) {
	switch x := v.(type) {
	case int:
		return big.NewInt(int64(x)), true
	case int64:
		return big.NewInt(x), true
	case int32:
		return big.NewInt(int64(x)), true
	case uint:
		return new(big.Int).SetUint64(uint64(x)), true
	case uint64:
		return new(big.Int).SetUint64(x), true
	case *big.Int:
		if x == nil {
			return nil, false
		}
		return new(big.Int).Set(x), true
	case json.Number:
		s := x.String()
		if strings.ContainsAny(s, ".eE") {
			return nil, false
		}
		bi, ok := new(big.Int).SetString(s, 10)
		return bi, ok
	default:
		return nil, false
	}
}

func toAnySlice(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	if s, ok := v.([]any); ok {
		return s, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return nil, false
	}
	out := make([]any, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}
