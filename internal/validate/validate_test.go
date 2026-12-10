package validate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ruet_nightwatch/internal/model"
)

func validTransferJSON() string {
	return `{
		"session_id": "S-014",
		"seq": 6,
		"type": "TRANSFER",
		"ts": "2026-12-10T23:20:00+06:00",
		"received_at": "2026-12-10T23:20:03+06:00",
		"customer": {
			"id": "C-113",
			"segment": "SALARIED",
			"age_band": "26-35",
			"account_age_days": 1460,
			"last_active_days": 1,
			"avg_monthly_out": 30000,
			"home_geo": "Rajshahi"
		},
		"account_id": "A-113",
		"amount": 15000,
		"rail": "NPSB",
		"device_id": "D-ff02",
		"geo": "Dhaka",
		"counterparty": {
			"account_id": "X-771",
			"bank": "Eastern Bank",
			"name": "Rakib Traders",
			"first_seen": null
		},
		"memo": "invest bonus"
	}`
}

func assertValidationCode(t *testing.T, body []byte, wantCode string) {
	t.Helper()
	_, err := ParseAndValidateEvent(body)
	if err == nil {
		t.Fatalf("expected error %s, got nil for %s", wantCode, string(body))
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	if ve.Code != wantCode {
		t.Fatalf("validation code = %s (%s), want %s", ve.Code, ve.Message, wantCode)
	}
}

func TestMalformedJSON(t *testing.T) {
	t.Parallel()

	cases := []string{
		``,
		`{bad`,
		`null`,
		`[]`,
		`"hello"`,
		`123`,
		`{"session_id":"S-1"}{"extra":1}`,
	}
	for _, tc := range cases {
		assertValidationCode(t, []byte(tc), model.ErrMalformedJSON)
	}
}

func TestUnknownType(t *testing.T) {
	t.Parallel()

	body := `{
		"session_id": "S-1",
		"seq": 1,
		"type": "CRYPTO_WIRE",
		"ts": "2026-12-10T22:00:00+06:00",
		"received_at": "2026-12-10T22:00:01+06:00"
	}`
	assertValidationCode(t, []byte(body), model.ErrUnknownType)
}

func TestMissingFields(t *testing.T) {
	t.Parallel()

	cases := []string{
		// Missing type
		`{"session_id":"S-1","seq":1,"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00"}`,
		// Null type
		`{"session_id":"S-1","seq":1,"type":null,"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00"}`,
		// Missing counterparty.first_seen key entirely
		`{
			"session_id":"S-1","seq":2,"type":"TRANSFER",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":100,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
			"counterparty":{"account_id":"X-1","bank":"B","name":"N"}
		}`,
		// Missing amount on BILL_PAY
		`{
			"session_id":"S-1","seq":2,"type":"BILL_PAY",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","biller_category":"ELECTRICITY"
		}`,
	}
	for _, tc := range cases {
		assertValidationCode(t, []byte(tc), model.ErrMissingField)
	}
}

func TestInvalidFields(t *testing.T) {
	t.Parallel()

	cases := []string{
		// Non-positive amount
		`{
			"session_id":"S-1","seq":2,"type":"BILL_PAY",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":0,"biller_category":"ELECTRICITY"
		}`,
		// Decimal amount 100.0
		`{
			"session_id":"S-1","seq":2,"type":"BILL_PAY",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":100.0,"biller_category":"ELECTRICITY"
		}`,
		// String amount
		`{
			"session_id":"S-1","seq":2,"type":"BILL_PAY",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":"100","biller_category":"ELECTRICITY"
		}`,
		// Wrong timestamp offset
		`{"session_id":"S-1","seq":1,"type":"SESSION_END","ts":"2026-12-10T22:00:00Z","received_at":"2026-12-10T22:00:00+06:00"}`,
		// Invalid calendar date in timestamp
		`{"session_id":"S-1","seq":1,"type":"SESSION_END","ts":"2026-02-30T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00"}`,
		// seq < 1
		`{"session_id":"S-1","seq":0,"type":"SESSION_END","ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00"}`,
		// Unknown rail
		`{
			"session_id":"S-1","seq":2,"type":"TRANSFER",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":100,"rail":"SWIFT","device_id":"D-1","geo":"Dhaka",
			"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":"2026-01-01"}
		}`,
		// Bad first_seen date
		`{
			"session_id":"S-1","seq":2,"type":"TRANSFER",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"account_id":"A-1","amount":100,"rail":"NPSB","device_id":"D-1","geo":"Dhaka",
			"counterparty":{"account_id":"X-1","bank":"B","name":"N","first_seen":"2026-13-01"}
		}`,
		// Boolean success must be bool, not integer
		`{
			"session_id":"S-1","seq":2,"type":"LOGIN",
			"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
			"customer":{"id":"C-1","segment":"SALARIED","age_band":"26-35","account_age_days":10,"last_active_days":1,"avg_monthly_out":0,"home_geo":"Dhaka"},
			"device_id":"D-1","geo":"Dhaka","success":1
		}`,
	}
	for _, tc := range cases {
		assertValidationCode(t, []byte(tc), model.ErrInvalidField)
	}
}

func TestValidEdgeCasesAndLargeIntegers(t *testing.T) {
	t.Parallel()

	// >53-bit integer, optional memo absent, extra unknown fields ignored.
	body := `{
		"extra_top": {"nested": 42},
		"session_id": "S-1",
		"seq": 2,
		"type": "MFS_CASHOUT",
		"ts": "2026-12-10T22:00:00+06:00",
		"received_at": "2026-12-10T22:00:00+06:00",
		"customer": {
			"id": "C-1",
			"segment": "ELDERLY",
			"age_band": "60+",
			"account_age_days": 0,
			"last_active_days": 365,
			"avg_monthly_out": 0,
			"home_geo": "Sylhet",
			"extra_cust": true
		},
		"account_id": "A-1",
		"amount": 9007199254740993,
		"agent_id": "AG-9",
		"geo": "Sylhet"
	}`

	ev, err := ParseAndValidateEvent([]byte(body))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev.Amount != 9007199254740993 {
		t.Fatalf("Amount = %d, want 9007199254740993", ev.Amount)
	}
	if ev.Memo != nil {
		t.Fatalf("Memo = %v, want nil", *ev.Memo)
	}
}

func TestCanonicalPayloadOrderInvariant(t *testing.T) {
	t.Parallel()

	a := validTransferJSON()
	b := `{
		"memo": "invest bonus",
		"amount": 15000,
		"counterparty": {
			"first_seen": null,
			"name": "Rakib Traders",
			"bank": "Eastern Bank",
			"account_id": "X-771"
		},
		"geo": "Dhaka",
		"device_id": "D-ff02",
		"rail": "NPSB",
		"account_id": "A-113",
		"customer": {
			"home_geo": "Rajshahi",
			"avg_monthly_out": 30000,
			"last_active_days": 1,
			"account_age_days": 1460,
			"age_band": "26-35",
			"segment": "SALARIED",
			"id": "C-113"
		},
		"received_at": "2026-12-10T23:25:00+06:00",
		"ts": "2026-12-10T23:20:00+06:00",
		"type": "TRANSFER",
		"seq": 6,
		"session_id": "S-014"
	}`

	evA, err := ParseAndValidateEvent([]byte(a))
	if err != nil {
		t.Fatalf("parse A: %v", err)
	}
	evB, err := ParseAndValidateEvent([]byte(b))
	if err != nil {
		t.Fatalf("parse B: %v", err)
	}
	if !bytes.Equal(evA.CanonicalPayload, evB.CanonicalPayload) {
		t.Fatalf("canonical payloads differ:\nA: %s\nB: %s", evA.CanonicalPayload, evB.CanonicalPayload)
	}
}

func TestValidateAccounts(t *testing.T) {
	t.Parallel()

	known := map[string]struct{}{
		"A-113": {},
	}

	ev, err := ParseAndValidateEvent([]byte(validTransferJSON()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// External X-771 on NPSB is allowed.
	if err := ValidateAccounts(ev, known); err != nil {
		t.Fatalf("unexpected error on NPSB external counterparty: %v", err)
	}

	// Unknown sender account.
	if err := ValidateAccounts(ev, map[string]struct{}{}); err == nil {
		t.Fatal("expected UNKNOWN_ACCOUNT, got nil")
	} else {
		var ve *ValidationError
		errors.As(err, &ve)
		if ve.Code != model.ErrUnknownAccount {
			t.Fatalf("code = %s, want UNKNOWN_ACCOUNT", ve.Code)
		}
	}

	// INTERNAL transfer to unknown counterparty account.
	internalBody := `{
		"session_id": "S-014", "seq": 6, "type": "TRANSFER",
		"ts": "2026-12-10T23:20:00+06:00", "received_at": "2026-12-10T23:20:03+06:00",
		"customer": {"id": "C-113", "segment": "SALARIED", "age_band": "26-35", "account_age_days": 1460, "last_active_days": 1, "avg_monthly_out": 30000, "home_geo": "Rajshahi"},
		"account_id": "A-113", "amount": 15000, "rail": "INTERNAL", "device_id": "D-ff02", "geo": "Dhaka",
		"counterparty": {"account_id": "A-999", "bank": "Byte City Bank", "name": "Unknown", "first_seen": null}
	}`
	evInt, err := ParseAndValidateEvent([]byte(internalBody))
	if err != nil {
		t.Fatalf("parse internal: %v", err)
	}
	err = ValidateAccounts(evInt, known)
	if err == nil {
		t.Fatal("expected UNKNOWN_ACCOUNT for INTERNAL unknown counterparty")
	}
	var ve *ValidationError
	errors.As(err, &ve)
	if ve.Code != model.ErrUnknownAccount {
		t.Fatalf("code = %s, want UNKNOWN_ACCOUNT", ve.Code)
	}
}

func TestNight0AllDeliveriesParseAndValidate(t *testing.T) {
	t.Parallel()

	rawFile, err := os.ReadFile(filepath.Join("..", "..", "rulebook", "Night_Watch_Night_0.json"))
	if err != nil {
		t.Fatalf("read Night_Watch_Night_0.json: %v", err)
	}

	var trace struct {
		Deliveries []struct {
			Event json.RawMessage `json:"event"`
		} `json:"deliveries"`
	}
	if err := json.Unmarshal(rawFile, &trace); err != nil {
		t.Fatalf("unmarshal Night 0: %v", err)
	}
	if len(trace.Deliveries) == 0 {
		t.Fatal("expected deliveries in Night 0")
	}

	knownAccounts := map[string]struct{}{}
	for i, d := range trace.Deliveries {
		ev, err := ParseAndValidateEvent(d.Event)
		if err != nil {
			t.Fatalf("delivery[%d] failed validation: %v", i, err)
		}
		if ev.Type == model.EventSessionStart {
			for _, acct := range ev.Config.Accounts {
				knownAccounts[acct.AccountID] = struct{}{}
			}
		}
		if err := ValidateAccounts(ev, knownAccounts); err != nil {
			t.Fatalf("delivery[%d] failed account validation: %v", i, err)
		}
	}
}
