package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
)

type config struct {
	baseURL       string
	night0Path    string
	skipLLMHealth bool
	uniqueSession bool
}

var httpClient = &http.Client{Timeout: 12 * time.Second}

func main() {
	var cfg config
	flag.StringVar(&cfg.baseURL, "base-url", "http://localhost:8080", "Base URL of the Night Watch server")
	flag.StringVar(&cfg.night0Path, "night0", "rulebook/Night_Watch_Night_0.json", "Path to Night_Watch_Night_0.json")
	flag.BoolVar(&cfg.skipLLMHealth, "skip-llm-health", false, "Skip GET /health/llm check")
	flag.BoolVar(&cfg.uniqueSession, "unique-session", true, "Use a unique session_id suffix for Night 0 replay")
	flag.Parse()

	cfg.baseURL = strings.TrimRight(cfg.baseURL, "/")

	checks := []struct {
		name string
		fn   func(config) error
	}{
		{"1. Health (/health & /health/llm)", checkHealth},
		{"2. Night 0 Golden Replay (with [4,3] OOO wave)", checkNight0Replay},
		{"3. 30-Goroutine Concurrent Burst", checkConcurrentBurst},
		{"4. OOO gap_timeout_ms + >=4s Late 409 STALE_SEQ", checkGapTimeoutAndStaleSeq},
		{"5. Duplicate Replay After RULES_UPDATE & 409 PAYLOAD_MISMATCH", checkDuplicateAfterRulesUpdate},
		{"6. 400 (no seq consume) vs 422 (seq consumed)", check400Vs422SeqConsumption},
		{"7. Live LLM Uncached Rule Compilation", checkLiveLLMCompilation},
		{"8. Adversarial Nested LLM Rules (not+any+contains_any+unknown)", checkAdversarialLLMRules},
	}

	failed := 0
	for _, c := range checks {
		start := time.Now()
		if err := c.fn(cfg); err != nil {
			fmt.Printf("[FAIL] %s (%s): %v\n", c.name, time.Since(start).Round(time.Millisecond), err)
			failed++
		} else {
			fmt.Printf("[PASS] %s (%s)\n", c.name, time.Since(start).Round(time.Millisecond))
		}
	}

	if failed > 0 {
		fmt.Fprintf(os.Stderr, "\n%d/%d checks failed.\n", failed, len(checks))
		os.Exit(1)
	}
	fmt.Printf("\nAll %d/%d checks passed against %s.\n", len(checks), len(checks), cfg.baseURL)
}

func checkHealth(cfg config) error {
	status, body, err := doGet(cfg.baseURL + "/health")
	if err != nil {
		return fmt.Errorf("GET /health: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET /health status=%d body=%s", status, body)
	}
	var h map[string]any
	if err := json.Unmarshal(body, &h); err != nil || h["status"] != "ok" {
		return fmt.Errorf("GET /health unexpected body: %s", body)
	}

	if !cfg.skipLLMHealth {
		status, body, err = doGet(cfg.baseURL + "/health/llm")
		if err != nil {
			return fmt.Errorf("GET /health/llm: %w", err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET /health/llm status=%d body=%s", status, body)
		}
		var lh map[string]any
		if err := json.Unmarshal(body, &lh); err != nil || lh["status"] != "ok" || lh["llm"] != "ok" {
			return fmt.Errorf("GET /health/llm unexpected body: %s", body)
		}
	}
	return nil
}

type night0File struct {
	Waves []struct {
		Kind  string `json:"kind"`
		Order []int  `json:"order"`
	} `json:"waves"`
	Deliveries []night0Delivery `json:"deliveries"`
}

type night0Delivery struct {
	Event  map[string]any `json:"event"`
	Wave   string         `json:"wave"`
	Block  *int           `json:"block"`
	Status int            `json:"status"`
	Body   map[string]any `json:"body"`
}

func checkNight0Replay(cfg config) error {
	raw, err := os.ReadFile(cfg.night0Path)
	if err != nil {
		return fmt.Errorf("read %s: %w", cfg.night0Path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n0 night0File
	if err := dec.Decode(&n0); err != nil {
		return fmt.Errorf("decode %s: %w", cfg.night0Path, err)
	}

	sessionOverride := ""
	if cfg.uniqueSession {
		sessionOverride = fmt.Sprintf("S-014-verify-%d", time.Now().UnixNano())
	}

	i := 0
	for i < len(n0.Deliveries) {
		d := n0.Deliveries[i]
		if d.Wave != "ooo" {
			if err := sendAndVerifyDelivery(cfg.baseURL, d, sessionOverride); err != nil {
				return err
			}
			i++
			continue
		}

		// Collect contiguous OOO wave block.
		blockID := 0
		if d.Block != nil {
			blockID = *d.Block
		}
		var waveDeliveries []night0Delivery
		for i < len(n0.Deliveries) && n0.Deliveries[i].Wave == "ooo" {
			b := 0
			if n0.Deliveries[i].Block != nil {
				b = *n0.Deliveries[i].Block
			}
			if b != blockID {
				break
			}
			waveDeliveries = append(waveDeliveries, n0.Deliveries[i])
			i++
		}

		// Order launches according to waves[blockID].order if available.
		ordered := orderWaveDeliveries(waveDeliveries, n0, blockID)
		var wg sync.WaitGroup
		errCh := make(chan error, len(ordered))
		for idx, wd := range ordered {
			if idx > 0 {
				time.Sleep(25 * time.Millisecond)
			}
			wg.Add(1)
			go func(del night0Delivery) {
				defer wg.Done()
				if err := sendAndVerifyDelivery(cfg.baseURL, del, sessionOverride); err != nil {
					errCh <- err
				}
			}(wd)
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			if e != nil {
				return e
			}
		}
	}
	return nil
}

func orderWaveDeliveries(wave []night0Delivery, n0 night0File, blockID int) []night0Delivery {
	if blockID >= len(n0.Waves) || len(n0.Waves[blockID].Order) == 0 {
		return wave
	}
	bySeq := make(map[int]night0Delivery, len(wave))
	for _, d := range wave {
		if seqNum, ok := d.Event["seq"].(json.Number); ok {
			if s, err := seqNum.Int64(); err == nil {
				bySeq[int(s)] = d
			}
		}
	}
	var ordered []night0Delivery
	for _, seq := range n0.Waves[blockID].Order {
		if d, ok := bySeq[seq]; ok {
			ordered = append(ordered, d)
		}
	}
	if len(ordered) != len(wave) {
		return wave
	}
	return ordered
}

func sendAndVerifyDelivery(baseURL string, d night0Delivery, sessionOverride string) error {
	ev := make(map[string]any, len(d.Event))
	for k, v := range d.Event {
		ev[k] = v
	}
	if sessionOverride != "" {
		ev["session_id"] = sessionOverride
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	status, body, err := doPost(baseURL+"/decide", payload)
	if err != nil {
		return fmt.Errorf("seq %v POST /decide: %w", ev["seq"], err)
	}
	if status != d.Status {
		return fmt.Errorf("seq %v status=%d want=%d body=%s", ev["seq"], status, d.Status, body)
	}

	got, err := decodeJSONMap(body)
	if err != nil {
		return fmt.Errorf("seq %v invalid json response: %w", ev["seq"], err)
	}

	for _, field := range []string{"decision", "reason_codes", "matched_rules", "actions", "balance_after", "facts"} {
		wantVal, hasWant := d.Body[field]
		if !hasWant {
			continue
		}
		gotVal, hasGot := got[field]
		if !hasGot {
			return fmt.Errorf("seq %v missing field %q in response: %s", ev["seq"], field, body)
		}
		if !reflect.DeepEqual(gotVal, wantVal) {
			return fmt.Errorf("seq %v field %q mismatch:\ngot:  %#v\nwant: %#v", ev["seq"], field, gotVal, wantVal)
		}
	}
	return nil
}

func checkConcurrentBurst(cfg config) error {
	sid := fmt.Sprintf("S-burst-%d", time.Now().UnixNano())
	if err := startSession(cfg.baseURL, sid, 10000, 1500, []map[string]any{}); err != nil {
		return err
	}

	const total = 30
	type res struct {
		seq      int
		status   int
		decision string
		reason   string
		balAfter int64
		err      error
	}
	results := make([]res, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		seq := i + 2
		wg.Add(1)
		go func(idx, s int) {
			defer wg.Done()
			ev := makeBillPay(sid, s, 1000)
			st, body, err := doPostJSON(cfg.baseURL+"/decide", ev)
			if err != nil {
				results[idx] = res{seq: s, err: err}
				return
			}
			m, err := decodeJSONMap(body)
			if err != nil {
				results[idx] = res{seq: s, status: st, err: err}
				return
			}
			dec, _ := m["decision"].(string)
			var rsn string
			if rc, ok := m["reason_codes"].([]any); ok && len(rc) > 0 {
				rsn, _ = rc[0].(string)
			}
			var bal int64
			if bn, ok := m["balance_after"].(json.Number); ok {
				bal, _ = bn.Int64()
			}
			results[idx] = res{seq: s, status: st, decision: dec, reason: rsn, balAfter: bal}
		}(i, seq)
	}
	wg.Wait()

	approved := 0
	declined := 0
	var finalBal int64 = -1
	for _, r := range results {
		if r.err != nil {
			return fmt.Errorf("seq %d error: %w", r.seq, r.err)
		}
		if r.status != http.StatusOK {
			return fmt.Errorf("seq %d status=%d", r.seq, r.status)
		}
		switch r.decision {
		case "APPROVE":
			approved++
		case "DECLINE":
			declined++
			if r.reason != "INSUFFICIENT_FUNDS" {
				return fmt.Errorf("seq %d unexpected decline reason %q", r.seq, r.reason)
			}
		default:
			return fmt.Errorf("seq %d unexpected decision %q", r.seq, r.decision)
		}
		if r.balAfter < 0 {
			return fmt.Errorf("seq %d negative balance_after %d", r.seq, r.balAfter)
		}
		if r.seq == total+1 {
			finalBal = r.balAfter
		}
	}
	if approved != 10 || declined != 20 || finalBal != 0 {
		return fmt.Errorf("expected 10 APPROVE, 20 DECLINE, final balance 0; got %d APPROVE, %d DECLINE, final balance %d", approved, declined, finalBal)
	}
	return nil
}

func checkGapTimeoutAndStaleSeq(cfg config) error {
	sid := fmt.Sprintf("S-gap-%d", time.Now().UnixNano())
	if err := startSession(cfg.baseURL, sid, 50000, 1500, []map[string]any{}); err != nil {
		return err
	}

	// Send seq=3 (skipping seq=2). Server should hold ~1.5s and then return 200 ACK.
	seq3 := makeLogin(sid, 3, "2026-12-10T22:35:00+06:00")
	st, body, err := doPostJSON(cfg.baseURL+"/decide", seq3)
	if err != nil {
		return err
	}
	if st != http.StatusOK {
		return fmt.Errorf("seq 3 expected 200 after gap timeout, got %d body=%s", st, body)
	}

	// Wait >= 4s and send late seq=2 -> must return 409 STALE_SEQ.
	time.Sleep(4 * time.Second)
	seq2 := makeLogin(sid, 2, "2026-12-10T22:32:00+06:00")
	st, body, err = doPostJSON(cfg.baseURL+"/decide", seq2)
	if err != nil {
		return err
	}
	if st != http.StatusConflict {
		return fmt.Errorf("late seq 2 expected 409, got %d body=%s", st, body)
	}
	m, _ := decodeJSONMap(body)
	if m["error"] != "STALE_SEQ" {
		return fmt.Errorf("late seq 2 expected error=STALE_SEQ, got %s", body)
	}
	return nil
}

func checkDuplicateAfterRulesUpdate(cfg config) error {
	sid := fmt.Sprintf("S-dup-%d", time.Now().UnixNano())
	holdRule := map[string]any{
		"id":       "R-HOLD-1",
		"priority": 10,
		"enabled":  true,
		"text":     "If the amount is 1000 Taka or more, then hold it for the analysts as card testing, and don't check any further rules.",
	}
	if err := startSession(cfg.baseURL, sid, 10000, 1500, []map[string]any{holdRule}); err != nil {
		return err
	}

	// seq=2 -> HOLD, balance_after=8500
	ev2 := makeBillPay(sid, 2, 1500)
	st1, body1, err := doPostJSON(cfg.baseURL+"/decide", ev2)
	if err != nil {
		return err
	}
	if st1 != http.StatusOK {
		return fmt.Errorf("seq 2 expected 200, got %d body=%s", st1, body1)
	}
	m1, _ := decodeJSONMap(body1)
	if m1["decision"] != "HOLD" {
		return fmt.Errorf("seq 2 expected HOLD, got %s", body1)
	}

	// seq=3 -> RULES_UPDATE to empty rules (default APPROVE)
	upd := map[string]any{
		"session_id":  sid,
		"seq":         3,
		"ts":          "2026-12-10T22:35:00+06:00",
		"received_at": "2026-12-10T22:35:00+06:00",
		"type":        "RULES_UPDATE",
		"rules": map[string]any{
			"version": "R-NEW",
			"default": map[string]any{"decision": "APPROVE", "reason": "NONE"},
			"rules":   []map[string]any{},
		},
	}
	stUpd, bodyUpd, err := doPostJSON(cfg.baseURL+"/decide", upd)
	if err != nil || stUpd != http.StatusOK {
		return fmt.Errorf("seq 3 RULES_UPDATE failed: status=%d err=%v body=%s", stUpd, err, bodyUpd)
	}

	// Replay seq=2 with a different received_at -> must still return exact original HOLD response
	ev2Dup := makeBillPay(sid, 2, 1500)
	ev2Dup["received_at"] = "2026-12-10T22:45:00+06:00"
	st2, body2, err := doPostJSON(cfg.baseURL+"/decide", ev2Dup)
	if err != nil {
		return err
	}
	if st2 != st1 || !bytes.Equal(bytes.TrimSpace(body1), bytes.TrimSpace(body2)) {
		return fmt.Errorf("duplicate replay mismatch:\norig (%d): %s\nreplay (%d): %s", st1, body1, st2, body2)
	}

	// Replay seq=2 with different amount -> 409 PAYLOAD_MISMATCH
	ev2Diff := makeBillPay(sid, 2, 2000)
	stDiff, bodyDiff, err := doPostJSON(cfg.baseURL+"/decide", ev2Diff)
	if err != nil {
		return err
	}
	if stDiff != http.StatusConflict {
		return fmt.Errorf("payload mismatch expected 409, got %d body=%s", stDiff, bodyDiff)
	}
	md, _ := decodeJSONMap(bodyDiff)
	if md["error"] != "PAYLOAD_MISMATCH" {
		return fmt.Errorf("expected PAYLOAD_MISMATCH, got %s", bodyDiff)
	}
	return nil
}

func check400Vs422SeqConsumption(cfg config) error {
	sid := fmt.Sprintf("S-400-422-%d", time.Now().UnixNano())
	if err := startSession(cfg.baseURL, sid, 10000, 1500, []map[string]any{}); err != nil {
		return err
	}

	// 1. Malformed JSON -> 400
	st, body, err := doPost(cfg.baseURL+"/decide", []byte(`{bad json`))
	if err != nil || st != http.StatusBadRequest {
		return fmt.Errorf("malformed json expected 400, got %d err=%v body=%s", st, err, body)
	}

	// 2. Missing field on seq=2 -> 400 (must NOT consume seq=2)
	badSeq2 := map[string]any{
		"session_id":  sid,
		"seq":         2,
		"ts":          "2026-12-10T22:32:00+06:00",
		"received_at": "2026-12-10T22:32:00+06:00",
		"type":        "LOGIN",
		// missing customer, device_id, geo, success
	}
	st, body, err = doPostJSON(cfg.baseURL+"/decide", badSeq2)
	if err != nil || st != http.StatusBadRequest {
		return fmt.Errorf("missing field expected 400, got %d err=%v body=%s", st, err, body)
	}

	// 3. Valid seq=2 -> must succeed with 200 ACK (proving 400 did not consume seq=2)
	st, body, err = doPostJSON(cfg.baseURL+"/decide", makeLogin(sid, 2, "2026-12-10T22:32:00+06:00"))
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("valid seq=2 after 400 expected 200, got %d err=%v body=%s", st, err, body)
	}

	// 4. Uncompilable RULES_UPDATE on seq=3 -> 422 COMPILATION_FAILED (DOES consume seq=3)
	badRules := map[string]any{
		"session_id":  sid,
		"seq":         3,
		"ts":          "2026-12-10T22:33:00+06:00",
		"received_at": "2026-12-10T22:33:00+06:00",
		"type":        "RULES_UPDATE",
		"rules": map[string]any{
			"version": "R-BAD",
			"default": map[string]any{"decision": "APPROVE", "reason": "NONE"},
			"rules": []map[string]any{
				{"id": "R-EMPTY", "priority": 10, "enabled": true, "text": ""},
			},
		},
	}
	st, body, err = doPostJSON(cfg.baseURL+"/decide", badRules)
	if err != nil || st != http.StatusUnprocessableEntity {
		return fmt.Errorf("uncompilable RULES_UPDATE expected 422, got %d err=%v body=%s", st, err, body)
	}

	// 5. Replay same seq=3 -> must return same 422
	st, body, err = doPostJSON(cfg.baseURL+"/decide", badRules)
	if err != nil || st != http.StatusUnprocessableEntity {
		return fmt.Errorf("replay of 422 seq=3 expected 422, got %d err=%v body=%s", st, err, body)
	}

	// 6. Different payload on seq=3 -> must return 409 PAYLOAD_MISMATCH
	st, body, err = doPostJSON(cfg.baseURL+"/decide", makeLogin(sid, 3, "2026-12-10T22:33:00+06:00"))
	if err != nil || st != http.StatusConflict {
		return fmt.Errorf("different payload on 422 seq=3 expected 409, got %d err=%v body=%s", st, err, body)
	}

	// 7. seq=4 -> must succeed with 200 ACK
	st, body, err = doPostJSON(cfg.baseURL+"/decide", makeLogin(sid, 4, "2026-12-10T22:34:00+06:00"))
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=4 after 422 expected 200, got %d err=%v body=%s", st, err, body)
	}
	return nil
}

func checkLiveLLMCompilation(cfg config) error {
	if cfg.skipLLMHealth {
		fmt.Print("   (skipped via -skip-llm-health) ")
		return nil
	}
	sid := fmt.Sprintf("S-llm-%d", time.Now().UnixNano())
	llmRule := map[string]any{
		"id":       "R-LLM-1",
		"priority": 10,
		"enabled":  true,
		"text":     `If the customer's segment is "GENERAL" and the customer's average monthly outgoing amount is less than 5000 Taka, then hold it for the analysts as a dormant reactivation, and don't check any further rules.`,
	}
	if err := startSession(cfg.baseURL, sid, 20000, 1500, []map[string]any{llmRule}); err != nil {
		return err
	}

	// seq=2: matches R-LLM-1 (GENERAL + avg_monthly_out 1000 < 5000) -> HOLD
	evMatch := makeBillPay(sid, 2, 1500)
	evMatch["customer"] = map[string]any{
		"id":               "C-1",
		"segment":          "GENERAL",
		"age_band":         "26-35",
		"avg_monthly_out":  1000,
		"home_geo":         "Dhaka",
		"account_age_days": 365,
		"last_active_days": 1,
	}
	st, body, err := doPostJSON(cfg.baseURL+"/decide", evMatch)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=2 matching LLM rule failed: status=%d err=%v body=%s", st, err, body)
	}
	m, _ := decodeJSONMap(body)
	if m["decision"] != "HOLD" || fmt.Sprint(m["matched_rules"]) != "[R-LLM-1]" || fmt.Sprint(m["reason_codes"]) != "[DORMANT_REACTIVATION]" {
		return fmt.Errorf("seq=2 unexpected response for LLM rule: %s", body)
	}

	// seq=3: does not match R-LLM-1 (SALARIED + avg_monthly_out 30000) -> APPROVE
	evNoMatch := makeBillPay(sid, 3, 1500)
	st, body, err = doPostJSON(cfg.baseURL+"/decide", evNoMatch)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=3 non-matching LLM rule failed: status=%d err=%v body=%s", st, err, body)
	}
	m2, _ := decodeJSONMap(body)
	if m2["decision"] != "APPROVE" || fmt.Sprint(m2["matched_rules"]) != "[]" {
		return fmt.Errorf("seq=3 unexpected response for non-matching LLM rule: %s", body)
	}
	return nil
}

func checkAdversarialLLMRules(cfg config) error {
	if cfg.skipLLMHealth {
		fmt.Print("   (skipped via -skip-llm-health) ")
		return nil
	}
	sid := fmt.Sprintf("S-adv-llm-%d", time.Now().UnixNano())
	advRules := []map[string]any{
		{
			"id":       "R-ADV-NOT-ANY",
			"priority": 10,
			"enabled":  true,
			"text":     `If it is not the case that the customer's segment is "ELDERLY", and either the memo contains any of these, ignoring case: "invest", "ক্যাশ" or the customer's account age in days is less than 30, then hold it for the analysts as a social engineering scam, and keep checking the rest.`,
		},
		{
			"id":       "R-ADV-UNKNOWN",
			"priority": 20,
			"enabled":  true,
			"text":     `If the customer's external fraud risk score is 80 or more, then decline it as mule activity, and don't check any further rules.`,
		},
	}
	if err := startSession(cfg.baseURL, sid, 50000, 1500, advRules); err != nil {
		return err
	}

	// seq=2: SALARIED + memo "Quick INVEST bonus" -> matches R-ADV-NOT-ANY (HOLD), R-ADV-UNKNOWN is missing -> false.
	evMatch := map[string]any{
		"session_id":  sid,
		"seq":         2,
		"ts":          "2026-12-10T22:32:00+06:00",
		"received_at": "2026-12-10T22:32:00+06:00",
		"type":        "TRANSFER",
		"customer":    makeCustomer(),
		"account_id":  "A-1",
		"amount":      5000,
		"rail":        "NPSB",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"counterparty": map[string]any{
			"account_id": "X-99",
			"bank":       "Pubali Bank",
			"name":       "Payee",
			"first_seen": nil,
		},
		"memo": "Quick INVEST bonus",
	}
	st, body, err := doPostJSON(cfg.baseURL+"/decide", evMatch)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=2 adversarial match failed: status=%d err=%v body=%s", st, err, body)
	}
	m, _ := decodeJSONMap(body)
	if m["decision"] != "HOLD" || fmt.Sprint(m["matched_rules"]) != "[R-ADV-NOT-ANY]" || fmt.Sprint(m["reason_codes"]) != "[SOCIAL_ENGINEERING_SCAM]" {
		return fmt.Errorf("seq=2 unexpected response: %s", body)
	}

	// seq=3: ELDERLY + memo "ক্যাশ" + account_age_days=10 -> NOT(ELDERLY) is false -> must APPROVE!
	elderlyCust := makeCustomer()
	elderlyCust["segment"] = "ELDERLY"
	elderlyCust["age_band"] = "60+"
	elderlyCust["account_age_days"] = 10
	evNoMatch := map[string]any{
		"session_id":  sid,
		"seq":         3,
		"ts":          "2026-12-10T22:33:00+06:00",
		"received_at": "2026-12-10T22:33:00+06:00",
		"type":        "TRANSFER",
		"customer":    elderlyCust,
		"account_id":  "A-1",
		"amount":      5000,
		"rail":        "NPSB",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"counterparty": map[string]any{
			"account_id": "X-99",
			"bank":       "Pubali Bank",
			"name":       "Payee",
			"first_seen": nil,
		},
		"memo": "ক্যাশ",
	}
	st, body, err = doPostJSON(cfg.baseURL+"/decide", evNoMatch)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=3 adversarial non-match failed: status=%d err=%v body=%s", st, err, body)
	}
	m2, _ := decodeJSONMap(body)
	if m2["decision"] != "APPROVE" || fmt.Sprint(m2["matched_rules"]) != "[]" {
		return fmt.Errorf("seq=3 unexpected response (expected APPROVE): %s", body)
	}

	// seq=4: SALARIED (NOT ELDERLY is true) + no memo match + account_age_days=365 -> must APPROVE (catches NOT(A AND B) scope errors!).
	evNoMatch2 := map[string]any{
		"session_id":  sid,
		"seq":         4,
		"ts":          "2026-12-10T22:34:00+06:00",
		"received_at": "2026-12-10T22:34:00+06:00",
		"type":        "TRANSFER",
		"customer":    makeCustomer(),
		"account_id":  "A-1",
		"amount":      5000,
		"rail":        "NPSB",
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"counterparty": map[string]any{
			"account_id": "X-99",
			"bank":       "Pubali Bank",
			"name":       "Payee",
			"first_seen": nil,
		},
		"memo": "monthly groceries",
	}
	st, body, err = doPostJSON(cfg.baseURL+"/decide", evNoMatch2)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("seq=4 adversarial scope check failed: status=%d err=%v body=%s", st, err, body)
	}
	m3, _ := decodeJSONMap(body)
	if m3["decision"] != "APPROVE" || fmt.Sprint(m3["matched_rules"]) != "[]" {
		return fmt.Errorf("seq=4 unexpected response (scope error, expected APPROVE): %s", body)
	}
	return nil
}

func startSession(baseURL, sid string, balance, gapTimeoutMS int64, rules []map[string]any) error {
	ev := map[string]any{
		"session_id":  sid,
		"seq":         1,
		"ts":          "2026-12-10T22:30:00+06:00",
		"received_at": "2026-12-10T22:30:00+06:00",
		"type":        "SESSION_START",
		"config": map[string]any{
			"night_start":            "2026-12-10T22:30:00+06:00",
			"night_end":              "2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour": 5,
			"gap_timeout_ms":         gapTimeoutMS,
			"accounts": []map[string]any{
				{"account_id": "A-1", "customer_id": "C-1", "balance": balance},
			},
			"rules": map[string]any{
				"version": "R-TEST",
				"default": map[string]any{"decision": "APPROVE", "reason": "NONE"},
				"rules":   rules,
			},
		},
	}
	st, body, err := doPostJSON(baseURL+"/decide", ev)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("SESSION_START %s failed: status=%d err=%v body=%s", sid, st, err, body)
	}
	return nil
}

func makeCustomer() map[string]any {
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

func makeLogin(sid string, seq int, ts string) map[string]any {
	return map[string]any{
		"session_id":  sid,
		"seq":         seq,
		"ts":          ts,
		"received_at": ts,
		"type":        "LOGIN",
		"customer":    makeCustomer(),
		"device_id":   "D-1",
		"geo":         "Dhaka",
		"success":     true,
	}
}

func makeBillPay(sid string, seq int, amount int64) map[string]any {
	ts := fmt.Sprintf("2026-12-10T22:%02d:00+06:00", 30+(seq%29))
	return map[string]any{
		"session_id":      sid,
		"seq":             seq,
		"ts":              ts,
		"received_at":     ts,
		"type":            "BILL_PAY",
		"customer":        makeCustomer(),
		"account_id":      "A-1",
		"amount":          amount,
		"biller_category": "ELECTRICITY",
	}
}

func doGet(url string) (int, []byte, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func doPostJSON(url string, payload any) (int, []byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	return doPost(url, b)
}

func doPost(url string, body []byte) (int, []byte, error) {
	resp, err := httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func decodeJSONMap(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	err := dec.Decode(&m)
	return m, err
}
