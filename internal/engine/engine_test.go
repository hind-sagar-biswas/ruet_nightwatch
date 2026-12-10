package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"ruet_nightwatch/internal/compiler"
	"ruet_nightwatch/internal/engine"
	"ruet_nightwatch/internal/model"
	"ruet_nightwatch/internal/rules"
	"ruet_nightwatch/internal/server"
	"ruet_nightwatch/internal/session"
)

func newTestHTTPServer(rc engine.RuleCompiler) *httptest.Server {
	eng := engine.New(rc)
	mgr := session.NewManager(eng.ProcessEvent)
	return httptest.NewServer(server.NewHandler(nil, mgr))
}

func postDecide(t *testing.T, url string, payload []byte) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url+"/decide", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /decide error: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body error: %v", err)
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode response JSON %q: %v", string(body), err)
	}
	return resp.StatusCode, m
}

func TestNight0GoldenReplayOverHTTP(t *testing.T) {
	t.Parallel()

	rawFile, err := os.ReadFile(filepath.Join("..", "..", "rulebook", "Night_Watch_Night_0.json"))
	if err != nil {
		t.Fatalf("read Night_Watch_Night_0.json: %v", err)
	}

	var trace struct {
		Deliveries []struct {
			Wave   string          `json:"wave"`
			Event  json.RawMessage `json:"event"`
			Status int             `json:"status"`
			Body   map[string]any  `json:"body"`
		} `json:"deliveries"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawFile))
	dec.UseNumber()
	if err := dec.Decode(&trace); err != nil {
		t.Fatalf("decode Night 0: %v", err)
	}

	comp := compiler.NewCompiler(nil) // deterministic §1.7 compiler only
	ts := newTestHTTPServer(engine.CompilerAdapter{Compiler: comp})
	defer ts.Close()

	// Deliveries: 0 (seq=1), 1 (seq=2), 2..3 (ooo: seq=3, seq=4 sent as [4, 3]), 4 (seq=5), 5 (seq=6), 6 (seq=7).
	assertMatch := func(idx int, gotStatus int, gotBody, wantBody map[string]any, wantStatus int) {
		t.Helper()
		if gotStatus != wantStatus {
			t.Fatalf("delivery[%d] status = %d, want %d (body=%v)", idx, gotStatus, wantStatus, gotBody)
		}
		for _, field := range []string{"decision", "reason_codes", "matched_rules", "actions"} {
			if !reflect.DeepEqual(gotBody[field], wantBody[field]) {
				t.Fatalf("delivery[%d] %s = %#v, want %#v", idx, field, gotBody[field], wantBody[field])
			}
		}
		if wantBal, ok := wantBody["balance_after"]; ok {
			if !reflect.DeepEqual(gotBody["balance_after"], wantBal) {
				t.Fatalf("delivery[%d] balance_after = %#v, want %#v", idx, gotBody["balance_after"], wantBal)
			}
			expl, _ := gotBody["explanation"].(string)
			if expl == "" {
				t.Fatalf("delivery[%d] expected non-empty explanation on money event", idx)
			}
		}
		if wantFacts, ok := wantBody["facts"]; ok {
			if !reflect.DeepEqual(gotBody["facts"], wantFacts) {
				t.Fatalf("delivery[%d] facts = %#v, want %#v", idx, gotBody["facts"], wantFacts)
			}
		}
	}

	// Delivery 0 (SESSION_START) and 1 (LOGIN).
	for i := 0; i < 2; i++ {
		st, body := postDecide(t, ts.URL, trace.Deliveries[i].Event)
		assertMatch(i, st, body, trace.Deliveries[i].Body, trace.Deliveries[i].Status)
	}

	// Out-of-order wave [4, 3]: send delivery[3] (seq=4) first, then delivery[2] (seq=3) 20ms later.
	var wg sync.WaitGroup
	var st3, st4 int
	var body3, body4 map[string]any

	wg.Add(1)
	go func() {
		defer wg.Done()
		st4, body4 = postDecide(t, ts.URL, trace.Deliveries[3].Event)
	}()
	time.Sleep(20 * time.Millisecond)
	wg.Add(1)
	go func() {
		defer wg.Done()
		st3, body3 = postDecide(t, ts.URL, trace.Deliveries[2].Event)
	}()
	wg.Wait()

	assertMatch(2, st3, body3, trace.Deliveries[2].Body, trace.Deliveries[2].Status)
	assertMatch(3, st4, body4, trace.Deliveries[3].Body, trace.Deliveries[3].Status)

	// Remaining sequential deliveries 4, 5, 6.
	for i := 4; i < len(trace.Deliveries); i++ {
		st, body := postDecide(t, ts.URL, trace.Deliveries[i].Event)
		assertMatch(i, st, body, trace.Deliveries[i].Body, trace.Deliveries[i].Status)
	}
}

type mockCompiler struct {
	fn func(raw model.RawRuleSet) (*rules.RuleSet, error)
}

func (m mockCompiler) Compile(ctx context.Context, raw model.RawRuleSet) (*rules.RuleSet, error) {
	return m.fn(raw)
}

func TestHoldCapacityFreezeAnalystVerdictAndConfirmedFraud(t *testing.T) {
	t.Parallel()

	rc := mockCompiler{fn: func(raw model.RawRuleSet) (*rules.RuleSet, error) {
		return &rules.RuleSet{
			Version: raw.Version,
			Default: raw.Default,
			Rules: []rules.Rule{
				{
					ID:       "R-FREEZE-BIG",
					Priority: 5,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(8000)},
					Then:     rules.Outcome{Decision: "DECLINE", Reason: "ACCOUNT_TAKEOVER", Freeze: true},
					Stop:     true,
				},
				{
					ID:       "R-HOLD-NEW",
					Priority: 10,
					Enabled:  true,
					When:     rules.Condition{Fact: "counterparty.is_new", Op: "eq", Value: true},
					Then:     rules.Outcome{Decision: "HOLD", Reason: "MULE_ACTIVITY"},
					Stop:     false,
				},
				{
					ID:       "R-CHECK-FRAUD",
					Priority: 20,
					Enabled:  true,
					When:     rules.Condition{Fact: "counterparty.confirmed_fraud", Op: "eq", Value: true},
					Then:     rules.Outcome{Decision: "DECLINE", Reason: "SOCIAL_ENGINEERING_SCAM"},
					Stop:     true,
				},
			},
		}, nil
	}}

	ts := newTestHTTPServer(rc)
	defer ts.Close()

	send := func(jsonStr string) (int, map[string]any) {
		return postDecide(t, ts.URL, []byte(jsonStr))
	}

	// seq=1: SESSION_START (A-1: 10000, A-2: 1000, hold_capacity_per_hour: 1)
	st, _ := send(`{
		"session_id":"S-BANK","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":1,"gap_timeout_ms":1500,
			"accounts":[
				{"account_id":"A-1","customer_id":"C-1","balance":10000},
				{"account_id":"A-2","customer_id":"C-2","balance":1000}
			],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`)
	if st != http.StatusOK {
		t.Fatalf("start status = %d", st)
	}

	// seq=2: INTERNAL TRANSFER 3000 from A-1 to A-2 -> HOLD (uses 1/1 capacity in 22:00 hour), balance A-1=7000, A-2 still 1000.
	_, b2 := send(`{
		"session_id":"S-BANK","seq":2,"type":"TRANSFER",
		"ts":"2026-12-10T22:10:00+06:00","received_at":"2026-12-10T22:10:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":3000,"rail":"INTERNAL","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"A-2","bank":"Byte City Bank","name":"C2","first_seen":null}
	}`)
	if b2["decision"] != "HOLD" || fmt.Sprint(b2["balance_after"]) != "7000" {
		t.Fatalf("seq=2 unexpected: %v", b2)
	}

	// seq=3: ANALYST_VERDICT LEGIT on seq=2 -> captures A-1 debit and credits A-2 to 4000! Capacity stays 1/1!
	send(`{"session_id":"S-BANK","seq":3,"type":"ANALYST_VERDICT","ts":"2026-12-10T22:12:00+06:00","received_at":"2026-12-10T22:12:00+06:00","ref_seq":2,"verdict":"LEGIT"}`)

	// seq=4: Another HOLD candidate in same 22:00 hour (amount 1000 to X-1) -> HOLD_CAPACITY_EXCEEDED flips to APPROVE, balance A-1=6000.
	_, b4 := send(`{
		"session_id":"S-BANK","seq":4,"type":"TRANSFER",
		"ts":"2026-12-10T22:20:00+06:00","received_at":"2026-12-10T22:20:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":1000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"Other","name":"X","first_seen":null}
	}`)
	if b4["decision"] != "APPROVE" || fmt.Sprint(b4["reason_codes"]) != "[HOLD_CAPACITY_EXCEEDED]" || fmt.Sprint(b4["matched_rules"]) != "[R-HOLD-NEW]" || fmt.Sprint(b4["balance_after"]) != "6000" {
		t.Fatalf("seq=4 unexpected: %v", b4)
	}

	// seq=5: ANALYST_VERDICT FRAUD on seq=4 (even though seq=4 was APPROVE!) -> sets X-1 confirmed_fraud=true, no money refund!
	send(`{"session_id":"S-BANK","seq":5,"type":"ANALYST_VERDICT","ts":"2026-12-10T22:25:00+06:00","received_at":"2026-12-10T22:25:00+06:00","ref_seq":4,"verdict":"FRAUD"}`)

	// seq=6: Transfer to X-1 in 23:00 hour (seen before, so R-HOLD-NEW doesn't match; R-CHECK-FRAUD matches confirmed_fraud=true!).
	_, b6 := send(`{
		"session_id":"S-BANK","seq":6,"type":"TRANSFER",
		"ts":"2026-12-10T23:05:00+06:00","received_at":"2026-12-10T23:05:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":500,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"Other","name":"X","first_seen":"2026-12-10"}
	}`)
	if b6["decision"] != "DECLINE" || fmt.Sprint(b6["reason_codes"]) != "[SOCIAL_ENGINEERING_SCAM]" || fmt.Sprint(b6["balance_after"]) != "6000" {
		t.Fatalf("seq=6 unexpected: %v", b6)
	}

	// seq=7: New Dhaka hour 23:00 has fresh hold capacity -> HOLD on A-1 for 2000, balance=4000; then seq=8 FRAUD verdict releases back to 6000!
	_, b7 := send(`{
		"session_id":"S-BANK","seq":7,"type":"TRANSFER",
		"ts":"2026-12-10T23:10:00+06:00","received_at":"2026-12-10T23:10:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":2000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-2","bank":"Other","name":"Y","first_seen":null}
	}`)
	if b7["decision"] != "HOLD" || fmt.Sprint(b7["balance_after"]) != "4000" {
		t.Fatalf("seq=7 unexpected: %v", b7)
	}
	send(`{"session_id":"S-BANK","seq":8,"type":"ANALYST_VERDICT","ts":"2026-12-10T23:12:00+06:00","received_at":"2026-12-10T23:12:00+06:00","ref_seq":7,"verdict":"FRAUD"}`)

	// seq=9: Freeze A-2 (balance 4000 -> wait: test insufficient funds first on A-2 for 5000, then freeze on A-1!).
	// On A-1 (balance now 6000): BILL_PAY 9000 -> Step 3 INSUFFICIENT_FUNDS (before rule engine!).
	_, b9 := send(`{
		"session_id":"S-BANK","seq":9,"type":"BILL_PAY",
		"ts":"2026-12-10T23:15:00+06:00","received_at":"2026-12-10T23:15:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":9000,"biller_category":"ELECTRICITY"
	}`)
	if b9["decision"] != "DECLINE" || fmt.Sprint(b9["reason_codes"]) != "[INSUFFICIENT_FUNDS]" || fmt.Sprint(b9["balance_after"]) != "6000" {
		t.Fatalf("seq=9 unexpected: %v", b9)
	}

	// seq=10: SALARY_CREDIT 5000 into A-1 -> balance becomes 11000.
	_, b10 := send(`{
		"session_id":"S-BANK","seq":10,"type":"SALARY_CREDIT",
		"ts":"2026-12-10T23:20:00+06:00","received_at":"2026-12-10T23:20:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":5000,"source":"Acme Corp"
	}`)
	if b10["decision"] != "APPROVE" || fmt.Sprint(b10["balance_after"]) != "11000" {
		t.Fatalf("seq=10 unexpected: %v", b10)
	}

	// seq=11: BILL_PAY 8000 on A-1 -> matches R-FREEZE-BIG (freeze: true), emits FREEZE action!
	_, b11 := send(`{
		"session_id":"S-BANK","seq":11,"type":"BILL_PAY",
		"ts":"2026-12-10T23:25:00+06:00","received_at":"2026-12-10T23:25:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":8000,"biller_category":"ELECTRICITY"
	}`)
	if b11["decision"] != "DECLINE" || fmt.Sprint(b11["matched_rules"]) != "[R-FREEZE-BIG]" || len(b11["actions"].([]any)) != 1 {
		t.Fatalf("seq=11 unexpected: %v", b11)
	}

	// seq=12: Subsequent BILL_PAY 100 on frozen A-1 -> Step 2 ACCOUNT_FROZEN!
	_, b12 := send(`{
		"session_id":"S-BANK","seq":12,"type":"BILL_PAY",
		"ts":"2026-12-10T23:30:00+06:00","received_at":"2026-12-10T23:30:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":100,"biller_category":"ELECTRICITY"
	}`)
	if b12["decision"] != "DECLINE" || fmt.Sprint(b12["reason_codes"]) != "[ACCOUNT_FROZEN]" {
		t.Fatalf("seq=12 unexpected: %v", b12)
	}

	// seq=13: REMITTANCE_IN 2000 into frozen A-1 -> still credited (13000)!
	_, b13 := send(`{
		"session_id":"S-BANK","seq":13,"type":"REMITTANCE_IN",
		"ts":"2026-12-10T23:35:00+06:00","received_at":"2026-12-10T23:35:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":2000,"source_country":"UK"
	}`)
	if b13["decision"] != "APPROVE" || fmt.Sprint(b13["balance_after"]) != "13000" {
		t.Fatalf("seq=13 unexpected: %v", b13)
	}
}

func TestCompilation422FallbackAndEmptyFactsObject(t *testing.T) {
	t.Parallel()

	rc := mockCompiler{fn: func(raw model.RawRuleSet) (*rules.RuleSet, error) {
		if raw.Version == "BAD" {
			return nil, errors.New("cannot compile")
		}
		return &rules.RuleSet{
			Version: raw.Version,
			Default: raw.Default,
			Rules: []rules.Rule{
				{
					ID:       "R-EVT-ONLY",
					Priority: 10,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(500)},
					Then:     rules.Outcome{Decision: "HOLD", Reason: "CARD_TESTING"},
					Stop:     true,
				},
			},
		}, nil
	}}

	ts := newTestHTTPServer(rc)
	defer ts.Close()

	// Failed SESSION_START -> 422, duplicate replays 422, session still exists with empty rules (uses default DECLINE).
	badStart := []byte(`{
		"session_id":"S-422","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":1500,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":5000}],
			"rules":{"version":"BAD","default":{"decision":"DECLINE","reason":"NONE"},"rules":[]}
		}
	}`)
	st, b1 := postDecide(t, ts.URL, badStart)
	if st != http.StatusUnprocessableEntity || b1["error"] != "COMPILATION_FAILED" {
		t.Fatalf("bad start = %d %v, want 422 COMPILATION_FAILED", st, b1)
	}
	stDup, b1Dup := postDecide(t, ts.URL, badStart)
	if stDup != http.StatusUnprocessableEntity || b1Dup["error"] != "COMPILATION_FAILED" {
		t.Fatalf("bad start dup = %d %v", stDup, b1Dup)
	}

	// seq=2 uses fallback default DECLINE.
	st2, b2 := postDecide(t, ts.URL, []byte(`{
		"session_id":"S-422","seq":2,"type":"BILL_PAY",
		"ts":"2026-12-10T22:05:00+06:00","received_at":"2026-12-10T22:05:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":100,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":500,"biller_category":"GAS"
	}`))
	if st2 != http.StatusOK || b2["decision"] != "DECLINE" {
		t.Fatalf("seq=2 after failed start = %d %v", st2, b2)
	}

	// seq=3 valid RULES_UPDATE succeeds, seq=4 failed RULES_UPDATE keeps seq=3 ruleset active!
	postDecide(t, ts.URL, []byte(`{
		"session_id":"S-422","seq":3,"type":"RULES_UPDATE",
		"ts":"2026-12-10T22:06:00+06:00","received_at":"2026-12-10T22:06:00+06:00",
		"rules":{"version":"GOOD","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
	}`))
	st4, _ := postDecide(t, ts.URL, []byte(`{
		"session_id":"S-422","seq":4,"type":"RULES_UPDATE",
		"ts":"2026-12-10T22:07:00+06:00","received_at":"2026-12-10T22:07:00+06:00",
		"rules":{"version":"BAD","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
	}`))
	if st4 != http.StatusUnprocessableEntity {
		t.Fatalf("seq=4 bad update = %d, want 422", st4)
	}

	// seq=5 runs GOOD ruleset (event.amount >= 500 -> HOLD) and must serialize "facts": {} (empty map, not omitted!).
	_, b5 := postDecide(t, ts.URL, []byte(`{
		"session_id":"S-422","seq":5,"type":"BILL_PAY",
		"ts":"2026-12-10T22:08:00+06:00","received_at":"2026-12-10T22:08:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":100,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":500,"biller_category":"GAS"
	}`))
	if b5["decision"] != "HOLD" {
		t.Fatalf("seq=5 decision = %v, want HOLD", b5["decision"])
	}
	factsObj, hasFacts := b5["facts"].(map[string]any)
	if !hasFacts || len(factsObj) != 0 {
		t.Fatalf("seq=5 facts = %#v (hasFacts=%v), want empty {}", b5["facts"], hasFacts)
	}
}

func TestConcurrent30GoroutineBurstNoOverspend(t *testing.T) {
	t.Parallel()

	rc := mockCompiler{fn: func(raw model.RawRuleSet) (*rules.RuleSet, error) {
		return &rules.RuleSet{Version: raw.Version, Default: raw.Default}, nil
	}}
	ts := newTestHTTPServer(rc)
	defer ts.Close()

	// Opening balance 10000; 30 concurrent BILL_PAY of 500 each -> max 20 can be approved!
	postDecide(t, ts.URL, []byte(`{
		"session_id":"S-BURST","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":1500,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":10000}],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`))

	var mu sync.Mutex
	approved := 0
	declined := 0
	var wg sync.WaitGroup

	for seq := 2; seq <= 31; seq++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			payload := fmt.Sprintf(`{
				"session_id":"S-BURST","seq":%d,"type":"BILL_PAY",
				"ts":"2026-12-10T22:01:%02d+06:00","received_at":"2026-12-10T22:01:%02d+06:00",
				"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":100,"home_geo":"Dhaka"},
				"account_id":"A-1","amount":500,"biller_category":"GAS"
			}`, s, s, s)
			st, body := postDecide(t, ts.URL, []byte(payload))
			if st != http.StatusOK {
				t.Errorf("seq=%d status=%d body=%v", s, st, body)
				return
			}
			mu.Lock()
			switch body["decision"] {
			case "APPROVE":
				approved++
			case "DECLINE":
				if fmt.Sprint(body["reason_codes"]) != "[INSUFFICIENT_FUNDS]" {
					t.Errorf("seq=%d declined with %v, want INSUFFICIENT_FUNDS", s, body["reason_codes"])
				}
				declined++
			default:
				t.Errorf("seq=%d unexpected decision %v", s, body["decision"])
			}
			mu.Unlock()
		}(seq)
	}
	wg.Wait()

	if approved != 20 || declined != 10 {
		t.Fatalf("approved=%d declined=%d, want approved=20 declined=10", approved, declined)
	}
}

func TestMultipleMatchedRulesStrictestDecisionAndWinningReasonsOnly(t *testing.T) {
	t.Parallel()

	rc := mockCompiler{fn: func(raw model.RawRuleSet) (*rules.RuleSet, error) {
		return &rules.RuleSet{
			Version: raw.Version,
			Default: raw.Default,
			Rules: []rules.Rule{
				{
					ID:       "R-1-APPROVE",
					Priority: 5,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(100)},
					Then:     rules.Outcome{Decision: "APPROVE", Reason: "NONE"},
					Stop:     false,
				},
				{
					ID:       "R-2-HOLD",
					Priority: 10,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(500)},
					Then:     rules.Outcome{Decision: "HOLD", Reason: "CARD_TESTING"},
					Stop:     false,
				},
				{
					ID:       "R-3-DECLINE-1",
					Priority: 20,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(1000)},
					Then:     rules.Outcome{Decision: "DECLINE", Reason: "ACCOUNT_TAKEOVER", Freeze: false},
					Stop:     false,
				},
				{
					ID:       "R-4-DECLINE-2",
					Priority: 30,
					Enabled:  true,
					When:     rules.Condition{Fact: "event.amount", Op: "gte", Value: int64(1000)},
					Then:     rules.Outcome{Decision: "DECLINE", Reason: "MULE_ACTIVITY", Freeze: true},
					Stop:     false,
				},
			},
		}, nil
	}}

	ts := newTestHTTPServer(rc)
	defer ts.Close()

	postDecide(t, ts.URL, []byte(`{
		"session_id":"S-MULTI","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":1500,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":50000}],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`))

	st, body := postDecide(t, ts.URL, []byte(`{
		"session_id":"S-MULTI","seq":2,"type":"BILL_PAY",
		"ts":"2026-12-10T22:05:00+06:00","received_at":"2026-12-10T22:05:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":100,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":1500,"biller_category":"GAS"
	}`))
	if st != http.StatusOK {
		t.Fatalf("status = %d, want 200", st)
	}
	if body["decision"] != "DECLINE" {
		t.Fatalf("decision = %v, want DECLINE", body["decision"])
	}
	if got := fmt.Sprint(body["matched_rules"]); got != "[R-1-APPROVE R-2-HOLD R-3-DECLINE-1 R-4-DECLINE-2]" {
		t.Fatalf("matched_rules = %s", got)
	}
	// Must contain ONLY reasons from DECLINE rules (not CARD_TESTING from R-2-HOLD!).
	if got := fmt.Sprint(body["reason_codes"]); got != "[ACCOUNT_TAKEOVER MULE_ACTIVITY]" {
		t.Fatalf("reason_codes = %s, want [ACCOUNT_TAKEOVER MULE_ACTIVITY]", got)
	}
	if len(body["actions"].([]any)) != 1 {
		t.Fatalf("expected FREEZE action, got %v", body["actions"])
	}
}
