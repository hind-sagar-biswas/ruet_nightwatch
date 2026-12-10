package compiler

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestValidateCondition_ValidCases(t *testing.T) {
	cases := []struct {
		name string
		cond Condition
	}{
		{
			name: "empty all",
			cond: Condition{All: []Condition{}},
		},
		{
			name: "empty any",
			cond: Condition{Any: []Condition{}},
		},
		{
			name: "not wrapping leaf",
			cond: Condition{Not: &Condition{Fact: "event.amount", Op: OpGt, Value: int64(100)}},
		},
		{
			name: "unknown fact and unlisted f.* window",
			cond: Condition{
				All: []Condition{
					{Fact: "risk.score", Op: OpGte, Value: int64(80)},
					{Fact: "f.out_count_45m", Op: OpLt, Value: int64(3)},
				},
			},
		},
		{
			name: "empty in and not_in",
			cond: Condition{
				All: []Condition{
					{Fact: "event.rail", Op: OpIn, Value: []any{}},
					{Fact: "event.rail", Op: OpNotIn, Value: []any{}},
				},
			},
		},
		{
			name: "contains_any empty and non-empty",
			cond: Condition{
				Any: []Condition{
					{Fact: "event.memo", Op: OpContainsAny, Value: []any{}},
					{Fact: "event.memo", Op: OpContainsAny, Value: []any{"Cash", "GROCERY"}},
				},
			},
		},
		{
			name: "is_missing",
			cond: Condition{Fact: "event.memo", Op: OpIsMissing},
		},
		{
			name: "large json.Number >32-bit",
			cond: Condition{Fact: "event.amount", Op: OpGte, Value: json.Number("9007199254740993")},
		},
		{
			name: "strict type literal preserved",
			cond: Condition{
				All: []Condition{
					{Fact: "counterparty.is_new", Op: OpEq, Value: int64(1)},
					{Fact: "event.amount", Op: OpEq, Value: "7000"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateCondition(tc.cond); err != nil {
				t.Fatalf("expected valid condition, got error: %v", err)
			}
		})
	}
}

func TestValidateCondition_InvalidCases(t *testing.T) {
	cases := []struct {
		name string
		cond Condition
	}{
		{
			name: "empty condition",
			cond: Condition{},
		},
		{
			name: "mutually exclusive leaf and all",
			cond: Condition{
				Fact: "event.amount",
				Op:   OpGt,
				Value: int64(10),
				All:  []Condition{},
			},
		},
		{
			name: "invalid op",
			cond: Condition{Fact: "event.amount", Op: "regex", Value: "foo"},
		},
		{
			name: "gt with string",
			cond: Condition{Fact: "event.amount", Op: OpGt, Value: "100"},
		},
		{
			name: "gt with float json.Number",
			cond: Condition{Fact: "event.amount", Op: OpGt, Value: json.Number("10.5")},
		},
		{
			name: "contains_any with non-string element",
			cond: Condition{Fact: "event.memo", Op: OpContainsAny, Value: []any{123}},
		},
		{
			name: "is_missing with non-nil value",
			cond: Condition{Fact: "event.memo", Op: OpIsMissing, Value: true},
		},
		{
			name: "eq with nil value",
			cond: Condition{Fact: "event.memo", Op: OpEq, Value: nil},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCondition(tc.cond)
			if !errors.Is(err, ErrCompilationFailed) {
				t.Fatalf("expected ErrCompilationFailed, got %v", err)
			}
		})
	}
}

func TestValidateOutcome(t *testing.T) {
	if err := ValidateOutcome(Outcome{Decision: "DECLINE", Reason: "ACCOUNT_TAKEOVER", Freeze: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateOutcome(Outcome{Decision: "HOLD", Reason: "MULE_ACTIVITY", Freeze: true}); !errors.Is(err, ErrCompilationFailed) {
		t.Fatalf("expected ErrCompilationFailed for freeze on HOLD, got %v", err)
	}
	if err := ValidateOutcome(Outcome{Decision: "BLOCK", Reason: "NONE"}); !errors.Is(err, ErrCompilationFailed) {
		t.Fatalf("expected ErrCompilationFailed for invalid decision, got %v", err)
	}
	if err := ValidateOutcome(Outcome{Decision: "APPROVE", Reason: "UNKNOWN"}); !errors.Is(err, ErrCompilationFailed) {
		t.Fatalf("expected ErrCompilationFailed for invalid reason, got %v", err)
	}
}
