package compiler

import (
	"reflect"
	"testing"
)

func TestParseRuleDeterministic_Night0R1AndR2(t *testing.T) {
	r1Text := "If the customer's SIM was swapped 60 minutes ago or less, and it's a transfer to a payee they have never paid before, and on top of both of those either the amount is 50000 Taka or more or the account has already sent 1 or more outgoing payments (transfers, MFS cash-outs, card payments or bill payments) in the 10 minutes before this one, then decline it as an account takeover, freeze the account, and don't check any further rules."
	r2Text1 := "Decline it as an account takeover and freeze the account when three things come together: the customer's latest SIM swap was 60 minutes ago or less, it's a transfer to a payee this customer has never paid before, and either the amount is at least 50000 Taka or this account already made at least 1 outgoing payment (a transfer, MFS cash-out, card payment or bill payment) in the 10 minutes before this one. Once that matches, don't check any further rules."
	r2Text2 := "If the customer has failed to log in 2 or more times in the 45 minutes before this event, and their SIM was swapped 60 minutes ago or less, hold it for the analysts as an account takeover, and keep checking the rest."

	wantRATO02 := compiledBody{
		When: Condition{
			All: []Condition{
				{Fact: "f.mins_since_sim_swap", Op: OpLte, Value: int64(60)},
				{Fact: "counterparty.is_new", Op: OpEq, Value: true},
				{
					Any: []Condition{
						{Fact: "event.amount", Op: OpGte, Value: int64(50000)},
						{Fact: "f.out_count_10m", Op: OpGte, Value: int64(1)},
					},
				},
			},
		},
		Then: Outcome{
			Decision: "DECLINE",
			Reason:   "ACCOUNT_TAKEOVER",
			Freeze:   true,
		},
		Stop: true,
	}

	got1, ok := parseRuleDeterministic(r1Text)
	if !ok {
		t.Fatalf("R-1 R-ATO-02 did not parse deterministically")
	}
	if !reflect.DeepEqual(got1, wantRATO02) {
		t.Fatalf("R-1 R-ATO-02 mismatch:\ngot:  %+v\nwant: %+v", got1, wantRATO02)
	}

	got2, ok := parseRuleDeterministic(r2Text1)
	if !ok {
		t.Fatalf("R-2 R-ATO-02 did not parse deterministically")
	}
	if !reflect.DeepEqual(got2, wantRATO02) {
		t.Fatalf("R-2 R-ATO-02 mismatch:\ngot:  %+v\nwant: %+v", got2, wantRATO02)
	}

	wantRATO03 := compiledBody{
		When: Condition{
			All: []Condition{
				{Fact: "f.failed_logins_45m", Op: OpGte, Value: int64(2)},
				{Fact: "f.mins_since_sim_swap", Op: OpLte, Value: int64(60)},
			},
		},
		Then: Outcome{
			Decision: "HOLD",
			Reason:   "ACCOUNT_TAKEOVER",
			Freeze:   false,
		},
		Stop: false,
	}

	got3, ok := parseRuleDeterministic(r2Text2)
	if !ok {
		t.Fatalf("R-2 R-ATO-03 did not parse deterministically")
	}
	if !reflect.DeepEqual(got3, wantRATO03) {
		t.Fatalf("R-2 R-ATO-03 mismatch:\ngot:  %+v\nwant: %+v", got3, wantRATO03)
	}
}

func TestParseRuleDeterministic_EdgeCases(t *testing.T) {
	cases := []struct {
		name string
		text string
		want compiledBody
	}{
		{
			name: "not wrapping leaf",
			text: "If it is not the case that the memo is missing or null, then approve it with no fraud reason, and keep checking the rest.",
			want: compiledBody{
				When: Condition{Not: &Condition{Fact: "event.memo", Op: OpIsMissing}},
				Then: Outcome{Decision: "APPROVE", Reason: "NONE", Freeze: false},
				Stop: false,
			},
		},
		{
			name: "empty all",
			text: "If all of an empty list of conditions are met, which is always true, then approve it with no fraud reason, and don't check any further rules.",
			want: compiledBody{
				When: Condition{All: []Condition{}},
				Then: Outcome{Decision: "APPROVE", Reason: "NONE", Freeze: false},
				Stop: true,
			},
		},
		{
			name: "empty in",
			text: `If the rail is one of an empty list of values, which is never true, then decline it as mule activity, and keep checking the rest.`,
			want: compiledBody{
				When: Condition{Fact: "event.rail", Op: OpIn, Value: []any{}},
				Then: Outcome{Decision: "DECLINE", Reason: "MULE_ACTIVITY", Freeze: false},
				Stop: false,
			},
		},
		{
			name: "explicit the number 1 on boolean fact",
			text: `If whether the payee is new equals the number 1, then hold it for the analysts as a social engineering scam, and keep checking the rest.`,
			want: compiledBody{
				When: Condition{Fact: "counterparty.is_new", Op: OpEq, Value: int64(1)},
				Then: Outcome{Decision: "HOLD", Reason: "SOCIAL_ENGINEERING_SCAM", Freeze: false},
				Stop: false,
			},
		},
		{
			name: "explicit the string 7000",
			text: `If the amount is equal to the string "7000", then decline it as card testing, and don't check any further rules.`,
			want: compiledBody{
				When: Condition{Fact: "event.amount", Op: OpEq, Value: "7000"},
				Then: Outcome{Decision: "DECLINE", Reason: "CARD_TESTING", Freeze: false},
				Stop: true,
			},
		},
		{
			name: "contains_any preserves Unicode and case",
			text: `If the memo contains any of these, ignoring case: "Cash", "GROCERY", "নগদ", then hold it as a dormant reactivation, and keep checking the rest.`,
			want: compiledBody{
				When: Condition{Fact: "event.memo", Op: OpContainsAny, Value: []any{"Cash", "GROCERY", "নগদ"}},
				Then: Outcome{Decision: "HOLD", Reason: "DORMANT_REACTIVATION", Freeze: false},
				Stop: false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRuleDeterministic(tc.text)
			if !ok {
				t.Fatalf("expected deterministic parse to succeed")
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
			}
		})
	}
}

func TestParseRuleDeterministic_AmbiguousMixedCombinators(t *testing.T) {
	// "it is not the case that A, and B" must NOT silently compile as NOT(A AND B); defer to LLM.
	ambiguousNot := "If it is not the case that the memo is missing or null, and the amount is 50000 or more, then hold it for the analysts as an account takeover, and keep checking the rest."
	if got, ok := parseRuleDeterministic(ambiguousNot); ok {
		t.Fatalf("expected ambiguous not+and to defer to LLM, got %+v", got)
	}

	// Explicit "either A or B and C" parses cleanly as ALL(ANY(A, B), C).
	groupedEitherAnd := `If either the rail is "NPSB" or the rail is "RTGS" and the amount is 50000 or more, then decline it as mule activity, and don't check any further rules.`
	gotEither, ok := parseRuleDeterministic(groupedEitherAnd)
	if !ok {
		t.Fatalf("expected grouped either+and to parse deterministically")
	}
	if len(gotEither.When.All) != 2 || len(gotEither.When.All[0].Any) != 2 {
		t.Fatalf("expected ALL(ANY(2), leaf), got %+v", gotEither.When)
	}

	// Explicit "it is not the case that both A and B" IS unambiguous and parses cleanly.
	unambiguousNotBoth := "If it is not the case that both the memo is missing or null and the amount is 50000 or more, then approve it with no fraud reason, and keep checking the rest."
	got, ok := parseRuleDeterministic(unambiguousNotBoth)
	if !ok {
		t.Fatalf("expected explicit not+both to parse deterministically")
	}
	if got.When.Not == nil || len(got.When.Not.All) != 2 {
		t.Fatalf("expected NOT(ALL(2)), got %+v", got.When)
	}
}
