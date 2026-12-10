package engine_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"ruet_nightwatch/internal/compiler"
	"ruet_nightwatch/internal/engine"
)

type stubLLM struct {
	replyBySubstring map[string]string
}

func (s *stubLLM) InteractJSON(ctx context.Context, modelOverride, systemInstruction, input string, schema any, maxOutputTokens int, thinkingLevel string) (string, error) {
	for substr, resp := range s.replyBySubstring {
		if strings.Contains(input, substr) {
			return resp, nil
		}
	}
	return `{"rules":[]}`, nil
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}

func baseCustomer() map[string]any {
	return map[string]any{
		"id":               "C-1",
		"segment":          "SALARIED",
		"age_band":         "26-35",
		"avg_monthly_out":  30000,
		"home_geo":         "Dhaka",
		"account_age_days": 365,
		"last_active_days": 1,
	}
}

func startSessionWithRules(t *testing.T, url, sid string, accounts []map[string]any, rawRules []map[string]any) {
	t.Helper()
	ev := map[string]any{
		"session_id":  sid,
		"seq":         1,
		"ts":          "2026-12-10T22:00:00+06:00",
		"received_at": "2026-12-10T22:00:00+06:00",
		"type":        "SESSION_START",
		"config": map[string]any{
			"night_start":            "2026-12-10T22:00:00+06:00",
			"night_end":              "2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour": 10,
			"gap_timeout_ms":         1500,
			"accounts":               accounts,
			"rules": map[string]any{
				"version": "R-EDGE",
				"default": map[string]any{"decision": "APPROVE", "reason": "NONE"},
				"rules":   rawRules,
			},
		},
	}
	st, body := postDecide(t, url, mustJSON(t, ev))
	if st != http.StatusOK || body["decision"] != "ACK" {
		t.Fatalf("SESSION_START failed: status=%d body=%v", st, body)
	}
}

func TestEdgeCases_StrictTypesMissingFactsAndBanglaContainsAny(t *testing.T) {
	t.Parallel()

	comp := compiler.NewCompiler(nil) // deterministic §1.7 parser
	ts := newTestHTTPServer(engine.CompilerAdapter{Compiler: comp})
	defer ts.Close()

	accounts := []map[string]any{
		{"account_id": "A-1", "customer_id": "C-1", "balance": 100000},
	}
	rules := []map[string]any{
		{
			"id":       "R-TYPE-MISMATCH",
			"priority": 10,
			"enabled":  true,
			"text":     `If whether the payee is new equals the number 1, then decline it as mule activity, and don't check any further rules.`,
		},
		{
			"id":       "R-MISSING-NEQ",
			"priority": 20,
			"enabled":  true,
			"text":     `If the memo is not equal to "ok", then hold it for the analysts as card testing, and don't check any further rules.`,
		},
		{
			"id":       "R-MISSING-NOT-IN",
			"priority": 30,
			"enabled":  true,
			"text":     `If the rail is none of these: "RTGS", then hold it for the analysts as card testing, and don't check any further rules.`,
		},
		{
			"id":       "R-CONTAINS-BANGLA",
			"priority": 5,
			"enabled":  true,
			"text":     `If the memo contains any of these, ignoring case: "নগদ", "CASH", then decline it as mule activity, and don't check any further rules.`,
		},
	}
	startSessionWithRules(t, ts.URL, "S-EDGE-1", accounts, rules)

	// seq=2: TRANSFER with first_seen=null (counterparty.is_new=true) and memo=null.
	// - R-TYPE-MISMATCH: true == 1 -> false (strict type mismatch!)
	// - R-MISSING-NEQ: null != "ok" -> false (missing fact on neq!)
	// - R-MISSING-NOT-IN: "NPSB" not in ["RTGS"] -> wait, TRANSFER has rail="NPSB", so let's use BILL_PAY for missing rail below!
	// Let's test BILL_PAY first (has no rail and no memo) at seq=2.
	billPay := map[string]any{
		"session_id":      "S-EDGE-1",
		"seq":             2,
		"ts":              "2026-12-10T22:05:00+06:00",
		"received_at":     "2026-12-10T22:05:00+06:00",
		"type":            "BILL_PAY",
		"customer":        baseCustomer(),
		"account_id":      "A-1",
		"amount":          1000,
		"biller_category": "ELECTRICITY",
	}
	st, body := postDecide(t, ts.URL, mustJSON(t, billPay))
	if st != http.StatusOK || body["decision"] != "APPROVE" {
		t.Fatalf("seq=2 expected APPROVE (all rules false on missing/type-mismatch), got status=%d body=%v", st, body)
	}

	// seq=3: TRANSFER with first_seen=null (counterparty.is_new=true), rail="RTGS", memo=null.
	// R-TYPE-MISMATCH (true == 1 -> false), R-MISSING-NEQ (null != "ok" -> false), R-MISSING-NOT-IN ("RTGS" not_in ["RTGS"] -> false), R-CONTAINS-BANGLA (null -> false).
	tr1 := map[string]any{
		"session_id":  "S-EDGE-1",
		"seq":         3,
		"ts":          "2026-12-10T22:06:00+06:00",
		"received_at": "2026-12-10T22:06:00+06:00",
		"type":        "TRANSFER",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"rail":        "RTGS",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"amount":      1000,
		"memo":        nil,
		"counterparty": map[string]any{
			"account_id": "X-1",
			"bank":       "Pubali Bank",
			"name":       "Payee",
			"first_seen": nil,
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, tr1))
	if st != http.StatusOK || body["decision"] != "APPROVE" {
		t.Fatalf("seq=3 expected APPROVE (strict type mismatch true != 1), got status=%d body=%v", st, body)
	}

	// seq=4: TRANSFER with Bangla memo "আমার নগদ টাকা" -> matches R-CONTAINS-BANGLA -> DECLINE.
	tr2 := map[string]any{
		"session_id":  "S-EDGE-1",
		"seq":         4,
		"ts":          "2026-12-10T22:07:00+06:00",
		"received_at": "2026-12-10T22:07:00+06:00",
		"type":        "TRANSFER",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"rail":        "RTGS",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"amount":      1000,
		"memo":        "আমার নগদ টাকা",
		"counterparty": map[string]any{
			"account_id": "X-1",
			"bank":       "Pubali Bank",
			"name":       "Payee",
			"first_seen": nil,
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, tr2))
	if st != http.StatusOK || body["decision"] != "DECLINE" {
		t.Fatalf("seq=4 expected DECLINE (Bangla contains_any), got status=%d body=%v", st, body)
	}

	// seq=5: TRANSFER with mixed-case "cAsH bonus" -> matches R-CONTAINS-BANGLA -> DECLINE.
	tr2["seq"] = 5
	tr2["ts"] = "2026-12-10T22:08:00+06:00"
	tr2["received_at"] = "2026-12-10T22:08:00+06:00"
	tr2["memo"] = "cAsH bonus"
	st, body = postDecide(t, ts.URL, mustJSON(t, tr2))
	if st != http.StatusOK || body["decision"] != "DECLINE" {
		t.Fatalf("seq=5 expected DECLINE (case-insensitive contains_any), got status=%d body=%v", st, body)
	}

	// seq=6: RULES_UPDATE with wrapped `not` around `neq` on missing memo -> flips false to true!
	upd := map[string]any{
		"session_id":  "S-EDGE-1",
		"seq":         6,
		"ts":          "2026-12-10T22:09:00+06:00",
		"received_at": "2026-12-10T22:09:00+06:00",
		"type":        "RULES_UPDATE",
		"rules": map[string]any{
			"version": "R-NOT-WRAP",
			"default": map[string]any{"decision": "APPROVE", "reason": "NONE"},
			"rules": []map[string]any{
				{
					"id":       "R-WRAPPED-NOT",
					"priority": 10,
					"enabled":  true,
					"text":     `If it is not the case that the memo is not equal to "ok", then hold it for the analysts as social engineering scam, and don't check any further rules.`,
				},
			},
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, upd))
	if st != http.StatusOK || body["decision"] != "ACK" {
		t.Fatalf("seq=6 RULES_UPDATE failed: status=%d body=%v", st, body)
	}

	// seq=7: BILL_PAY with missing memo -> inner neq is false, wrapped not is true -> HOLD!
	billPay["seq"] = 7
	billPay["ts"] = "2026-12-10T22:10:00+06:00"
	billPay["received_at"] = "2026-12-10T22:10:00+06:00"
	st, body = postDecide(t, ts.URL, mustJSON(t, billPay))
	if st != http.StatusOK || body["decision"] != "HOLD" {
		t.Fatalf("seq=7 expected HOLD (wrapped not on missing neq -> true), got status=%d body=%v", st, body)
	}
}

func TestEdgeCases_UnknownFactsAndUnlistedWindows(t *testing.T) {
	t.Parallel()

	llmStub := &stubLLM{
		replyBySubstring: map[string]string{
			"internal risk score": `{"rules":[{"index":0,"when":{"all":[{"fact":"risk_score","op":"gte","value":80},{"fact":"f.out_count_45m","op":"gte","value":2}]},"then":{"decision":"DECLINE","reason":"MULE_ACTIVITY","freeze":false},"stop":true}]}`,
			"failed logins in the 15 minutes": `{"rules":[{"index":0,"when":{"not":{"fact":"f.failed_logins_15m","op":"lt","value":3}},"then":{"decision":"HOLD","reason":"ACCOUNT_TAKEOVER","freeze":false},"stop":true}]}`,
		},
	}
	comp := compiler.NewCompiler(llmStub)
	ts := newTestHTTPServer(engine.CompilerAdapter{Compiler: comp})
	defer ts.Close()

	accounts := []map[string]any{
		{"account_id": "A-1", "customer_id": "C-1", "balance": 50000},
	}
	rules := []map[string]any{
		{
			"id":       "R-UNK-1",
			"priority": 10,
			"enabled":  true,
			"text":     "Decline as mule activity when internal risk score is at least 80 and outgoing payments in the 45 minutes before this event is 2 or more; don't check any further rules.",
		},
		{
			"id":       "R-UNK-NOT",
			"priority": 20,
			"enabled":  true,
			"text":     "Hold for analysts as account takeover when it is not the case that failed logins in the 15 minutes before this event is less than 3; don't check any further rules.",
		},
	}
	startSessionWithRules(t, ts.URL, "S-UNK-1", accounts, rules)

	billPay := map[string]any{
		"session_id":      "S-UNK-1",
		"seq":             2,
		"ts":              "2026-12-10T22:05:00+06:00",
		"received_at":     "2026-12-10T22:05:00+06:00",
		"type":            "BILL_PAY",
		"customer":        baseCustomer(),
		"account_id":      "A-1",
		"amount":          1000,
		"biller_category": "ELECTRICITY",
	}
	st, body := postDecide(t, ts.URL, mustJSON(t, billPay))
	if st != http.StatusOK {
		t.Fatalf("expected 200 (never 422 on unknown facts/windows), got %d body=%v", st, body)
	}
	// R-UNK-1 is false (missing facts); R-UNK-NOT has `not (missing < 3)` -> `not false` -> true -> HOLD!
	if body["decision"] != "HOLD" {
		t.Fatalf("expected HOLD from wrapped not around unlisted window, got %v", body)
	}
	facts, ok := body["facts"].(map[string]any)
	if !ok {
		t.Fatalf("expected facts map in response, got %T", body["facts"])
	}
	for _, key := range []string{"risk_score", "f.out_count_45m", "f.failed_logins_15m"} {
		if val, exists := facts[key]; exists && val != nil {
			t.Fatalf("expected %q to be omitted or null, got %v", key, val)
		}
	}
}

func TestEdgeCases_AllSixInclusiveCurrentFeatures(t *testing.T) {
	t.Parallel()

	comp := compiler.NewCompiler(nil)
	ts := newTestHTTPServer(engine.CompilerAdapter{Compiler: comp})
	defer ts.Close()

	accounts := []map[string]any{
		{"account_id": "A-1", "customer_id": "C-1", "balance": 200000},
		{"account_id": "A-2", "customer_id": "C-2", "balance": 200000},
	}
	rules := []map[string]any{
		{
			"id":       "R-INC-1",
			"priority": 10,
			"enabled":  true,
			"text":     "If the distinct agents in the 90 minutes before this event is 2 or more, then hold it for the analysts as mule activity, and keep checking the rest.",
		},
		{
			"id":       "R-INC-2",
			"priority": 20,
			"enabled":  true,
			"text":     "If the max card payment in the 120 minutes before this event is 5000 Taka or more, then hold it for the analysts as card testing, and keep checking the rest.",
		},
		{
			"id":       "R-INC-3",
			"priority": 30,
			"enabled":  true,
			"text":     "If the distinct senders to the payee in the 30 minutes before this event is 2 or more, then hold it for the analysts as mule activity, and keep checking the rest.",
		},
		{
			"id":       "R-INC-4",
			"priority": 40,
			"enabled":  true,
			"text":     "If the total outgoing amount including this event in the 30 minutes before this event is 15000 Taka or more, then hold it for the analysts as mule activity, and keep checking the rest.",
		},
		{
			"id":       "R-INC-5",
			"priority": 50,
			"enabled":  true,
			"text":     "If the distinct senders to the payee in the 15 minutes before this event is 2 or more, then hold it for the analysts as mule activity, and keep checking the rest.",
		},
		{
			"id":       "R-INC-6",
			"priority": 60,
			"enabled":  true,
			"text":     "If the distinct senders to the payee in the 60 minutes before this event is 2 or more, then hold it for the analysts as mule activity, and keep checking the rest.",
		},
	}
	startSessionWithRules(t, ts.URL, "S-INC-1", accounts, rules)

	// seq=2: MFS_CASHOUT on A-1 with agent AG-1 (1000) -> f.agents_90m=1 (includes current), f.out_sum_30m_inc=1000
	mfs1 := map[string]any{
		"session_id":  "S-INC-1",
		"seq":         2,
		"ts":          "2026-12-10T22:10:00+06:00",
		"received_at": "2026-12-10T22:10:00+06:00",
		"type":        "MFS_CASHOUT",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"agent_id":    "AG-1",
		"geo":         "Dhaka",
		"amount":      1000,
	}
	st, body := postDecide(t, ts.URL, mustJSON(t, mfs1))
	if st != http.StatusOK || body["decision"] != "APPROVE" {
		t.Fatalf("seq=2 expected APPROVE, got status=%d body=%v", st, body)
	}
	facts := body["facts"].(map[string]any)
	if facts["f.agents_90m"] != json.Number("1") || facts["f.out_sum_30m_inc"] != json.Number("1000") {
		t.Fatalf("seq=2 unexpected facts: %v", facts)
	}

	// seq=3: MFS_CASHOUT on A-1 with agent AG-2 (14000) -> f.agents_90m=2 (includes current!), f.out_sum_30m_inc=15000 (includes current!) -> HOLD
	mfs2 := map[string]any{
		"session_id":  "S-INC-1",
		"seq":         3,
		"ts":          "2026-12-10T22:15:00+06:00",
		"received_at": "2026-12-10T22:15:00+06:00",
		"type":        "MFS_CASHOUT",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"agent_id":    "AG-2",
		"geo":         "Dhaka",
		"amount":      14000,
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, mfs2))
	if st != http.StatusOK || body["decision"] != "HOLD" {
		t.Fatalf("seq=3 expected HOLD, got status=%d body=%v", st, body)
	}
	facts = body["facts"].(map[string]any)
	if facts["f.agents_90m"] != json.Number("2") || facts["f.out_sum_30m_inc"] != json.Number("15000") {
		t.Fatalf("seq=3 expected f.agents_90m=2 and f.out_sum_30m_inc=15000, got %v", facts)
	}

	// seq=4: CARD_TXN on A-1 with card CARD-1 (amount 5000) -> f.card_max_120m=5000 (includes current!) -> HOLD
	card1 := map[string]any{
		"session_id":  "S-INC-1",
		"seq":         4,
		"ts":          "2026-12-10T22:16:00+06:00",
		"received_at": "2026-12-10T22:16:00+06:00",
		"type":        "CARD_TXN",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"card_id":     "CARD-1",
		"entry_mode":  "ONLINE",
		"amount":      5000,
		"merchant": map[string]any{
			"id":       "M-1",
			"category": "ELECTRONICS",
			"country":  "BD",
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, card1))
	if st != http.StatusOK || body["decision"] != "HOLD" {
		t.Fatalf("seq=4 expected HOLD, got status=%d body=%v", st, body)
	}
	facts = body["facts"].(map[string]any)
	if facts["f.card_max_120m"] != json.Number("5000") {
		t.Fatalf("seq=4 expected f.card_max_120m=5000, got %v", facts)
	}

	// seq=5: TRANSFER from A-1 to X-CP (1000) -> f.cp_senders_30m=1, f.senders_15m=1, f.senders_to_cp_60m=1
	trA1 := map[string]any{
		"session_id":  "S-INC-1",
		"seq":         5,
		"ts":          "2026-12-10T22:20:00+06:00",
		"received_at": "2026-12-10T22:20:00+06:00",
		"type":        "TRANSFER",
		"customer":    baseCustomer(),
		"account_id":  "A-1",
		"rail":        "NPSB",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"amount":      1000,
		"counterparty": map[string]any{
			"account_id": "X-CP",
			"bank":       "Pubali Bank",
			"name":       "Target",
			"first_seen": nil,
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, trA1))
	if st != http.StatusOK {
		t.Fatalf("seq=5 failed: status=%d body=%v", st, body)
	}
	facts = body["facts"].(map[string]any)
	if facts["f.cp_senders_30m"] != json.Number("1") || facts["f.senders_15m"] != json.Number("1") || facts["f.senders_to_cp_60m"] != json.Number("1") {
		t.Fatalf("seq=5 expected all 3 sender counts == 1, got %v", facts)
	}

	// seq=6: TRANSFER from A-2 to X-CP (1000) within 15m -> f.cp_senders_30m=2, f.senders_15m=2, f.senders_to_cp_60m=2 (all include current!)
	cust2 := baseCustomer()
	cust2["id"] = "C-2"
	trA2 := map[string]any{
		"session_id":  "S-INC-1",
		"seq":         6,
		"ts":          "2026-12-10T22:25:00+06:00",
		"received_at": "2026-12-10T22:25:00+06:00",
		"type":        "TRANSFER",
		"customer":    cust2,
		"account_id":  "A-2",
		"rail":        "NPSB",
		"device_id":   "D-2",
		"geo":         "Dhaka",
		"amount":      1000,
		"counterparty": map[string]any{
			"account_id": "X-CP",
			"bank":       "Pubali Bank",
			"name":       "Target",
			"first_seen": nil,
		},
	}
	st, body = postDecide(t, ts.URL, mustJSON(t, trA2))
	if st != http.StatusOK || body["decision"] != "HOLD" {
		t.Fatalf("seq=6 expected HOLD, got status=%d body=%v", st, body)
	}
	facts = body["facts"].(map[string]any)
	if facts["f.cp_senders_30m"] != json.Number("2") || facts["f.senders_15m"] != json.Number("2") || facts["f.senders_to_cp_60m"] != json.Number("2") {
		t.Fatalf("seq=6 expected all 3 sender counts == 2, got %v", facts)
	}
}
