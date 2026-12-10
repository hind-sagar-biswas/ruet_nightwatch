package rules

import (
	"encoding/json"
	"reflect"
	"testing"

	"ruet_nightwatch/internal/model"
)

func mapLookup(m map[string]any) FactLookup {
	return func(name string) (any, bool) {
		v, ok := m[name]
		return v, ok
	}
}

func TestEvalOperatorsAndStrictTyping(t *testing.T) {
	t.Parallel()

	facts := mapLookup(map[string]any{
		"counterparty.is_new": true,
		"event.amount":        int64(50000),
		"event.memo":          "Cafe\u0301 Investment", // NFD e + combining acute
		"event.empty":         "",
		"event.nil_fact":      nil,
		"event.big":           json.Number("9007199254740995"),
	})

	cases := []struct {
		name string
		cond Condition
		want bool
	}{
		{"eq bool true", Condition{Fact: "counterparty.is_new", Op: "eq", Value: true}, true},
		{"eq bool vs int 1 strict mismatch", Condition{Fact: "counterparty.is_new", Op: "eq", Value: 1}, false},
		{"neq bool vs int 1 type mismatch is false", Condition{Fact: "counterparty.is_new", Op: "neq", Value: 1}, false},
		{"neq bool false", Condition{Fact: "counterparty.is_new", Op: "neq", Value: false}, true},
		{"neq missing fact is false", Condition{Fact: "missing.fact", Op: "neq", Value: "x"}, false},
		{"not wrapping neq missing fact is true", Condition{Not: &Condition{Fact: "missing.fact", Op: "neq", Value: "x"}}, true},
		{"is_missing absent", Condition{Fact: "missing.fact", Op: "is_missing"}, true},
		{"is_missing nil", Condition{Fact: "event.nil_fact", Op: "is_missing"}, true},
		{"is_missing empty string is present", Condition{Fact: "event.empty", Op: "is_missing"}, false},
		{"gt big int", Condition{Fact: "event.big", Op: "gt", Value: json.Number("9007199254740993")}, true},
		{"gt bool rejected", Condition{Fact: "counterparty.is_new", Op: "gt", Value: 0}, false},
		{"gte int", Condition{Fact: "event.amount", Op: "gte", Value: 50000}, true},
		{"lt int", Condition{Fact: "event.amount", Op: "lt", Value: 50000}, false},
		{"lte int", Condition{Fact: "event.amount", Op: "lte", Value: 50000}, true},
		{"in mixed types ignores wrong type", Condition{Fact: "event.amount", Op: "in", Value: []any{"50000", 50000}}, true},
		{"in empty array", Condition{Fact: "event.amount", Op: "in", Value: []any{}}, false},
		{"not_in empty array present", Condition{Fact: "event.amount", Op: "not_in", Value: []any{}}, true},
		{"not_in empty array missing is false", Condition{Fact: "missing.fact", Op: "not_in", Value: []any{}}, false},
		{"contains_any NFC + lowercase", Condition{Fact: "event.memo", Op: "contains_any", Value: []string{"café"}}, true},
		{"contains_any empty string matches present", Condition{Fact: "event.empty", Op: "contains_any", Value: []string{""}}, true},
		{"contains_any empty array", Condition{Fact: "event.memo", Op: "contains_any", Value: []string{}}, false},
		{"contains_any non-string", Condition{Fact: "event.amount", Op: "contains_any", Value: []string{"500"}}, false},
		{"empty all is true", Condition{All: []Condition{}}, true},
		{"empty any is false", Condition{Any: []Condition{}}, false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := EvalCondition(tc.cond, facts); got != tc.want {
				t.Fatalf("EvalCondition(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRuleSetSortAndReferencedFacts(t *testing.T) {
	t.Parallel()

	rs := &RuleSet{
		Version: "R-1",
		Default: model.RuleDefault{Decision: "APPROVE", Reason: "NONE"},
		Rules: []Rule{
			{ID: "R-B", Priority: 10, Enabled: true, When: Condition{Fact: "f.out_count_10m", Op: "gte", Value: 1}},
			{ID: "R-DISABLED", Priority: 1, Enabled: false, When: Condition{Fact: "f.card_30m", Op: "gte", Value: 1}},
			{ID: "R-A", Priority: 10, Enabled: true, When: Condition{All: []Condition{
				{Fact: "f.out_count_10m", Op: "gte", Value: 1},
				{Fact: "event.amount", Op: "gte", Value: 100},
				{Fact: "counterparty.is_new", Op: "eq", Value: true},
			}}},
			{ID: "R-FIRST", Priority: 5, Enabled: true, When: Condition{Fact: "txn.hour", Op: "eq", Value: 23}},
		},
	}

	sorted := rs.EnabledSorted()
	gotIDs := []string{sorted[0].ID, sorted[1].ID, sorted[2].ID}
	wantIDs := []string{"R-FIRST", "R-A", "R-B"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("sorted IDs = %v, want %v", gotIDs, wantIDs)
	}

	refs := rs.ReferencedFacts()
	// Disabled rule's f.card_30m must not appear; deduplicated.
	wantRefs := []string{"f.out_count_10m", "event.amount", "counterparty.is_new", "txn.hour"}
	if !reflect.DeepEqual(refs, wantRefs) {
		t.Fatalf("ReferencedFacts() = %v, want %v", refs, wantRefs)
	}
}
