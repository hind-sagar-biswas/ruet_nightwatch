package features

import (
	"fmt"
	"testing"

	"ruet_nightwatch/internal/model"
	"ruet_nightwatch/internal/validate"
)

func mustParseEvent(t *testing.T, jsonStr string) *model.Event {
	t.Helper()
	ev, err := validate.ParseAndValidateEvent([]byte(jsonStr))
	if err != nil {
		t.Fatalf("ParseAndValidateEvent failed: %v\npayload: %s", err, jsonStr)
	}
	return ev
}

func TestBuiltinFactsAndEventFields(t *testing.T) {
	t.Parallel()

	benAdd := mustParseEvent(t, `{
		"session_id":"S-1","seq":2,"type":"BENEFICIARY_ADD",
		"ts":"2026-12-10T22:10:30+06:00","received_at":"2026-12-10T22:10:31+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Rajshahi"},
		"beneficiary":{"account_id":"X-9","bank":"BRAC","name":"Payee"}
	}`)

	tr := mustParseEvent(t, `{
		"session_id":"S-1","seq":3,"type":"TRANSFER",
		"ts":"2026-12-10T22:25:00+06:00","received_at":"2026-12-10T22:25:02+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Rajshahi"},
		"account_id":"A-1","amount":15000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-9","bank":"BRAC","name":"Payee","first_seen":"2026-12-08"},
		"memo":""
	}`)

	ctx := LookupContext{
		Event:          tr,
		History:        []*model.Event{benAdd},
		AccountBalance: 75000,
		ConfirmedFraud: map[string]bool{"X-9": true},
	}

	checks := []struct {
		name string
		want any
		ok   bool
	}{
		{"account.balance", int64(75000), true},
		{"txn.hour", int64(22), true},
		{"txn.geo_is_home", false, true},
		{"txn.amount_pct_of_monthly_avg", int64(1500000), true}, // avg_monthly_out=0 -> max(1,0)=1
		{"counterparty.is_new", false, true},
		{"counterparty.first_seen_days", int64(2), true},
		{"counterparty.confirmed_fraud", true, true},
		{"counterparty.mins_since_beneficiary_add", int64(14), true}, // 14m30s -> 14
		{"event.memo", "", true},
		{"event.customer.segment", "SALARIED", true},
		{"event.nonexistent", nil, false},
		{"unknown.fact", nil, false},
	}
	for _, c := range checks {
		got, ok := ResolveFact(ctx, c.name)
		if ok != c.ok || got != c.want {
			t.Fatalf("ResolveFact(%s) = (%v, %v), want (%v, %v)", c.name, got, ok, c.want, c.ok)
		}
	}

	// On CARD_TXN, txn.geo_is_home and counterparty.* must be missing.
	card := mustParseEvent(t, `{
		"session_id":"S-1","seq":4,"type":"CARD_TXN",
		"ts":"2026-12-10T22:30:00+06:00","received_at":"2026-12-10T22:30:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":20000,"home_geo":"Rajshahi"},
		"account_id":"A-1","amount":500,"card_id":"CARD-1",
		"merchant":{"id":"M-1","category":"GROCERY","country":"BD"},"entry_mode":"POS"
	}`)
	cardCtx := LookupContext{Event: card, AccountBalance: 60000}
	if _, ok := ResolveFact(cardCtx, "txn.geo_is_home"); ok {
		t.Fatal("expected txn.geo_is_home missing on CARD_TXN")
	}
	if _, ok := ResolveFact(cardCtx, "counterparty.is_new"); ok {
		t.Fatal("expected counterparty.is_new missing on CARD_TXN")
	}
}

func TestFeaturesWindowsInclusiveCurrentAndMissingKeys(t *testing.T) {
	t.Parallel()

	loginFailOld := mustParseEvent(t, `{
		"session_id":"S-1","seq":2,"type":"LOGIN",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"device_id":"D-1","geo":"Dhaka","success":false
	}`)
	// Exactly 45m before 22:45:00 -> INCLUSIVE!
	loginFailBoundary := mustParseEvent(t, `{
		"session_id":"S-1","seq":3,"type":"LOGIN",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"device_id":"D-2","geo":"Dhaka","success":false
	}`)
	tr1 := mustParseEvent(t, `{
		"session_id":"S-1","seq":4,"type":"TRANSFER",
		"ts":"2026-12-10T22:20:00+06:00","received_at":"2026-12-10T22:20:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":12000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":null},
		"memo":"first"
	}`)
	// Latest transfer has memo: null -> f.last_memo must be missing!
	tr2NoMemo := mustParseEvent(t, `{
		"session_id":"S-1","seq":5,"type":"TRANSFER",
		"ts":"2026-12-10T22:30:00+06:00","received_at":"2026-12-10T22:30:00+06:00",
		"customer":{"id":"C-2","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":3000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":null},
		"memo":null
	}`)
	cashout := mustParseEvent(t, `{
		"session_id":"S-1","seq":6,"type":"MFS_CASHOUT",
		"ts":"2026-12-10T22:35:00+06:00","received_at":"2026-12-10T22:35:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":5000,"agent_id":"AG-1","geo":"Dhaka","memo":"cash memo"
	}`)
	curTransfer := mustParseEvent(t, `{
		"session_id":"S-1","seq":7,"type":"TRANSFER",
		"ts":"2026-12-10T22:45:00+06:00","received_at":"2026-12-10T22:45:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-2","amount":4000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":null}
	}`)
	// Use A-1 on a second check to verify account-keyed features too.
	curTransferA1 := mustParseEvent(t, `{
		"session_id":"S-1","seq":7,"type":"TRANSFER",
		"ts":"2026-12-10T22:45:00+06:00","received_at":"2026-12-10T22:45:00+06:00",
		"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":4000,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
		"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":null}
	}`)

	hist := []*model.Event{loginFailOld, loginFailBoundary, tr1, tr2NoMemo, cashout}

	// On curTransfer (account A-2, payee X-1, customer C-1, device D-1):
	ctxA2 := LookupContext{Event: curTransfer, History: hist, AccountBalance: 50000}
	// f.senders_15m (inclusive): tr2NoMemo at 22:30 (A-1) + curTransfer at 22:45 (A-2) -> 2 distinct accounts.
	if v, ok := ResolveFact(ctxA2, "f.senders_15m"); !ok || v != int64(2) {
		t.Fatalf("f.senders_15m = (%v, %v), want (2, true)", v, ok)
	}
	// f.cp_senders_30m (inclusive): A-1 and A-2 -> 2.
	if v, ok := ResolveFact(ctxA2, "f.cp_senders_30m"); !ok || v != int64(2) {
		t.Fatalf("f.cp_senders_30m = (%v, %v), want (2, true)", v, ok)
	}
	// f.payers_60m (exclusive): A-1 only -> 1.
	if v, ok := ResolveFact(ctxA2, "f.payers_60m"); !ok || v != int64(1) {
		t.Fatalf("f.payers_60m = (%v, %v), want (1, true)", v, ok)
	}
	// f.failed_logins_45m: 22:00:00 is inclusive at 22:45:00 -> 2.
	if v, ok := ResolveFact(ctxA2, "f.failed_logins_45m"); !ok || v != int64(2) {
		t.Fatalf("f.failed_logins_45m = (%v, %v), want (2, true)", v, ok)
	}
	// f.failed_logins_30m: 22:00:00 is outside 30m -> 0.
	if v, ok := ResolveFact(ctxA2, "f.failed_logins_30m"); !ok || v != int64(0) {
		t.Fatalf("f.failed_logins_30m = (%v, %v), want (0, true)", v, ok)
	}
	// Unlisted window f.failed_logins_15m -> missing!
	if _, ok := ResolveFact(ctxA2, "f.failed_logins_15m"); ok {
		t.Fatal("expected unlisted window f.failed_logins_15m to be missing")
	}
	// Unlisted window f.out_count_45m -> missing!
	if _, ok := ResolveFact(ctxA2, "f.out_count_45m"); ok {
		t.Fatal("expected unlisted window f.out_count_45m to be missing")
	}
	// Missing key card_id on TRANSFER -> f.card_30m must be missing, NOT 0!
	if _, ok := ResolveFact(ctxA2, "f.card_30m"); ok {
		t.Fatal("expected f.card_30m to be missing on TRANSFER without card_id")
	}
	// f.dev_people_60m: loginFailOld(C-1), tr1(C-1), tr2NoMemo(C-2) on D-1 -> 2.
	if v, ok := ResolveFact(ctxA2, "f.dev_people_60m"); !ok || v != int64(2) {
		t.Fatalf("f.dev_people_60m = (%v, %v), want (2, true)", v, ok)
	}
	// f.dev_big_60m: tr1 has amount 12000 >= 10000 on D-1 -> 1.
	if v, ok := ResolveFact(ctxA2, "f.dev_big_60m"); !ok || v != int64(1) {
		t.Fatalf("f.dev_big_60m = (%v, %v), want (1, true)", v, ok)
	}

	// On curTransferA1 (account A-1):
	ctxA1 := LookupContext{Event: curTransferA1, History: hist, AccountBalance: 50000}
	if _, ok := ResolveFact(ctxA1, "f.last_memo"); ok {
		t.Fatal("expected f.last_memo missing because latest transfer had memo=null")
	}
	if v, ok := ResolveFact(ctxA1, "f.last_out_memo"); !ok || v != "cash memo" {
		t.Fatalf("f.last_out_memo = (%v, %v), want ('cash memo', true)", v, ok)
	}
	// f.out_sum_30m (excludes current): tr1(12000 at 22:20) + tr2(3000 at 22:30) + cashout(5000 at 22:35) = 20000.
	if v, ok := ResolveFact(ctxA1, "f.out_sum_30m"); !ok || v != int64(20000) {
		t.Fatalf("f.out_sum_30m = (%v, %v), want (20000, true)", v, ok)
	}
	// f.out_sum_30m_inc (includes current +4000) = 24000.
	if v, ok := ResolveFact(ctxA1, "f.out_sum_30m_inc"); !ok || v != int64(24000) {
		t.Fatalf("f.out_sum_30m_inc = (%v, %v), want (24000, true)", v, ok)
	}
	if v, ok := ResolveFact(ctxA1, "f.tr_max_60m"); !ok || v != int64(12000) {
		t.Fatalf("f.tr_max_60m = (%v, %v), want (12000, true)", v, ok)
	}

	// Response facts filtering: excludes event.* and unknown, emits nil for missing known features.
	respFacts := ComputeResponseFacts(ctxA2, []string{
		"event.amount",
		"f.out_count_45m",
		"f.card_30m",
		"f.failed_logins_45m",
		"counterparty.is_new",
	})
	if len(respFacts) != 3 {
		t.Fatalf("len(respFacts) = %d, want 3 (%v)", len(respFacts), respFacts)
	}
	if _, exists := respFacts["event.amount"]; exists {
		t.Fatal("event.amount must not be in response facts")
	}
	if val, exists := respFacts["f.card_30m"]; !exists || val != nil {
		t.Fatalf("f.card_30m in response facts = (%v, %v), want (nil, true)", val, exists)
	}
}

func TestInclusiveCashoutAgentsAndCardMax(t *testing.T) {
	t.Parallel()

	prevCash := mustParseEvent(t, `{
		"session_id":"S-1","seq":2,"type":"MFS_CASHOUT",
		"ts":"2026-12-10T22:10:00+06:00","received_at":"2026-12-10T22:10:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":1000,"agent_id":"AG-1","geo":"Dhaka"
	}`)
	curCash := mustParseEvent(t, `{
		"session_id":"S-1","seq":3,"type":"MFS_CASHOUT",
		"ts":"2026-12-10T22:20:00+06:00","received_at":"2026-12-10T22:20:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":2000,"agent_id":"AG-2","geo":"Dhaka"
	}`)
	ctxCash := LookupContext{Event: curCash, History: []*model.Event{prevCash}}
	if v, ok := ResolveFact(ctxCash, "f.agents_90m"); !ok || v != int64(2) {
		t.Fatalf("f.agents_90m = (%v, %v), want (2, true)", v, ok)
	}

	curCard := mustParseEvent(t, `{
		"session_id":"S-1","seq":4,"type":"CARD_TXN",
		"ts":"2026-12-10T22:25:00+06:00","received_at":"2026-12-10T22:25:00+06:00",
		"customer":{"id":"C-1","segment":"GENERAL","age_band":"26-35","account_age_days":100,"last_active_days":1,"avg_monthly_out":1000,"home_geo":"Dhaka"},
		"account_id":"A-1","amount":95,"card_id":"CARD-1",
		"merchant":{"id":"M-1","category":"GROCERY","country":"BD"},"entry_mode":"ONLINE"
	}`)
	ctxCard := LookupContext{Event: curCard, History: []*model.Event{prevCash, curCash}}
	// f.card_max_120m includes current (95), whereas f.card_max_30m has no earlier card txns -> missing!
	if v, ok := ResolveFact(ctxCard, "f.card_max_120m"); !ok || v != int64(95) {
		t.Fatalf("f.card_max_120m = (%v, %v), want (95, true)", v, ok)
	}
	if _, ok := ResolveFact(ctxCard, "f.card_max_30m"); ok {
		t.Fatal("expected f.card_max_30m missing when no earlier card txns")
	}
	if v, ok := ResolveFact(ctxCard, "f.small_card_10m"); !ok || v != int64(0) {
		t.Fatalf("f.small_card_10m = (%v, %v), want (0, true)", v, ok)
	}
	_ = fmt.Sprint(ctxCard)
}
