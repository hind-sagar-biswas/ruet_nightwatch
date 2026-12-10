package validate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"ruet_nightwatch/internal/model"
)

// ValidationError represents a 400 Bad Request validation failure.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func errMalformed(msg string) error {
	return &ValidationError{Code: model.ErrMalformedJSON, Message: msg}
}

func errMissing(field string) error {
	return &ValidationError{Code: model.ErrMissingField, Message: "missing or null field: " + field}
}

func errInvalid(field, reason string) error {
	return &ValidationError{Code: model.ErrInvalidField, Message: fmt.Sprintf("invalid %s: %s", field, reason)}
}

func errUnknownType(t string) error {
	return &ValidationError{Code: model.ErrUnknownType, Message: "unknown event type: " + t}
}

func errUnknownAccount(acct string) error {
	return &ValidationError{Code: model.ErrUnknownAccount, Message: "unknown account: " + acct}
}

// ParseAndValidateEvent decodes a raw JSON request body and validates its envelope and type-specific schema.
// It does not check session existence (UNKNOWN_SESSION) or session account membership (UNKNOWN_ACCOUNT).
func ParseAndValidateEvent(body []byte) (*model.Event, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, errMalformed("invalid JSON")
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errMalformed("trailing content after JSON object")
	}

	raw, ok := root.(map[string]any)
	if !ok || raw == nil {
		return nil, errMalformed("top-level JSON value must be an object")
	}

	canonicalMap := make(map[string]any, len(raw))
	for k, v := range raw {
		if k == "received_at" {
			continue
		}
		canonicalMap[k] = v
	}
	canonical, err := json.Marshal(canonicalMap)
	if err != nil {
		return nil, errMalformed("cannot serialize JSON object")
	}

	ev := &model.Event{
		Raw:              raw,
		CanonicalPayload: canonical,
	}

	// Envelope fields: session_id, seq, type, ts, received_at.
	if ev.SessionID, err = requireNonEmptyString(raw, "session_id"); err != nil {
		return nil, err
	}
	if ev.Seq, err = requireInt64Min(raw, "seq", 1, "seq"); err != nil {
		return nil, err
	}
	if ev.Type, err = requireString(raw, "type"); err != nil {
		return nil, err
	}
	if !model.ValidEventTypes[ev.Type] {
		return nil, errUnknownType(ev.Type)
	}
	if ev.TS, ev.TSRaw, err = requireTimestamp(raw, "ts"); err != nil {
		return nil, err
	}
	if ev.ReceivedAt, _, err = requireTimestamp(raw, "received_at"); err != nil {
		return nil, err
	}

	switch ev.Type {
	case model.EventSessionStart:
		cfgMap, err := requireObject(raw, "config")
		if err != nil {
			return nil, err
		}
		cfg, err := parseSessionConfig(cfgMap)
		if err != nil {
			return nil, err
		}
		ev.Config = cfg

	case model.EventSessionEnd:
		// Envelope only.

	case model.EventRulesUpdate:
		rulesMap, err := requireObject(raw, "rules")
		if err != nil {
			return nil, err
		}
		rs, err := parseRuleSet(rulesMap, "rules")
		if err != nil {
			return nil, err
		}
		ev.Rules = rs

	case model.EventAnalystVerdict:
		if ev.RefSeq, err = requireInt64Min(raw, "ref_seq", 1, "ref_seq"); err != nil {
			return nil, err
		}
		if ev.Verdict, err = requireEnum(raw, "verdict", model.ValidVerdicts); err != nil {
			return nil, err
		}

	case model.EventBeneficiaryAdd:
		if ev.Customer, err = parseCustomerBlock(raw); err != nil {
			return nil, err
		}
		bMap, err := requireObject(raw, "beneficiary")
		if err != nil {
			return nil, err
		}
		b := &model.Beneficiary{}
		if b.AccountID, err = requireNonEmptyString(bMap, "account_id"); err != nil {
			return nil, prefixErr("beneficiary", err)
		}
		if b.Bank, err = requireString(bMap, "bank"); err != nil {
			return nil, prefixErr("beneficiary", err)
		}
		if b.Name, err = requireString(bMap, "name"); err != nil {
			return nil, prefixErr("beneficiary", err)
		}
		ev.Beneficiary = b

	case model.EventDeviceChange:
		if ev.Customer, err = parseCustomerBlock(raw); err != nil {
			return nil, err
		}
		if ev.OldDeviceID, err = requireNonEmptyString(raw, "old_device_id"); err != nil {
			return nil, err
		}
		if ev.NewDeviceID, err = requireNonEmptyString(raw, "new_device_id"); err != nil {
			return nil, err
		}

	case model.EventLogin:
		if ev.Customer, err = parseCustomerBlock(raw); err != nil {
			return nil, err
		}
		if ev.DeviceID, err = requireNonEmptyString(raw, "device_id"); err != nil {
			return nil, err
		}
		if ev.Geo, err = requireString(raw, "geo"); err != nil {
			return nil, err
		}
		success, err := requireBool(raw, "success")
		if err != nil {
			return nil, err
		}
		ev.Success = &success

	case model.EventPasswordReset:
		if ev.Customer, err = parseCustomerBlock(raw); err != nil {
			return nil, err
		}
		if ev.DeviceID, err = requireNonEmptyString(raw, "device_id"); err != nil {
			return nil, err
		}
		if ev.Method, err = requireString(raw, "method"); err != nil {
			return nil, err
		}

	case model.EventSimSwap:
		if ev.Customer, err = parseCustomerBlock(raw); err != nil {
			return nil, err
		}

	case model.EventSalaryCredit:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.Source, err = requireString(raw, "source"); err != nil {
			return nil, err
		}

	case model.EventRemittanceIn:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.SourceCountry, err = requireString(raw, "source_country"); err != nil {
			return nil, err
		}

	case model.EventBillPay:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.BillerCat, err = requireString(raw, "biller_category"); err != nil {
			return nil, err
		}

	case model.EventCardTxn:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.CardID, err = requireNonEmptyString(raw, "card_id"); err != nil {
			return nil, err
		}
		mMap, err := requireObject(raw, "merchant")
		if err != nil {
			return nil, err
		}
		m := &model.Merchant{}
		if m.ID, err = requireNonEmptyString(mMap, "id"); err != nil {
			return nil, prefixErr("merchant", err)
		}
		if m.Category, err = requireString(mMap, "category"); err != nil {
			return nil, prefixErr("merchant", err)
		}
		if m.Country, err = requireString(mMap, "country"); err != nil {
			return nil, prefixErr("merchant", err)
		}
		ev.Merchant = m
		if ev.EntryMode, err = requireEnum(raw, "entry_mode", model.ValidEntryModes); err != nil {
			return nil, err
		}

	case model.EventMFSCashout:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.AgentID, err = requireNonEmptyString(raw, "agent_id"); err != nil {
			return nil, err
		}
		if ev.Geo, err = requireString(raw, "geo"); err != nil {
			return nil, err
		}
		if ev.Memo, err = optionalString(raw, "memo"); err != nil {
			return nil, err
		}

	case model.EventTransfer:
		if err := parseBaseMoneyFields(raw, ev); err != nil {
			return nil, err
		}
		if ev.Rail, err = requireEnum(raw, "rail", model.ValidRails); err != nil {
			return nil, err
		}
		if ev.DeviceID, err = requireNonEmptyString(raw, "device_id"); err != nil {
			return nil, err
		}
		if ev.Geo, err = requireString(raw, "geo"); err != nil {
			return nil, err
		}
		cpMap, err := requireObject(raw, "counterparty")
		if err != nil {
			return nil, err
		}
		cp, err := parseCounterparty(cpMap)
		if err != nil {
			return nil, err
		}
		ev.Counterparty = cp
		if ev.Memo, err = optionalString(raw, "memo"); err != nil {
			return nil, err
		}
	}

	return ev, nil
}

// ValidateAccounts checks UNKNOWN_ACCOUNT for money events and INTERNAL transfers.
func ValidateAccounts(ev *model.Event, knownAccounts map[string]struct{}) error {
	if !model.IsMoneyEvent(ev.Type) {
		return nil
	}
	if _, ok := knownAccounts[ev.AccountID]; !ok {
		return errUnknownAccount(ev.AccountID)
	}
	if ev.Type == model.EventTransfer && ev.Rail == "INTERNAL" && ev.Counterparty != nil {
		if _, ok := knownAccounts[ev.Counterparty.AccountID]; !ok {
			return errUnknownAccount(ev.Counterparty.AccountID)
		}
	}
	return nil
}

func parseBaseMoneyFields(raw map[string]any, ev *model.Event) error {
	var err error
	if ev.Customer, err = parseCustomerBlock(raw); err != nil {
		return err
	}
	if ev.AccountID, err = requireNonEmptyString(raw, "account_id"); err != nil {
		return err
	}
	if ev.Amount, err = requireInt64Min(raw, "amount", 1, "amount"); err != nil {
		return err
	}
	ev.HasAmount = true
	return nil
}

func parseCustomerBlock(raw map[string]any) (*model.Customer, error) {
	cMap, err := requireObject(raw, "customer")
	if err != nil {
		return nil, err
	}
	c := &model.Customer{}
	if c.ID, err = requireNonEmptyString(cMap, "id"); err != nil {
		return nil, prefixErr("customer", err)
	}
	if c.Segment, err = requireEnum(cMap, "segment", model.ValidSegments); err != nil {
		return nil, prefixErr("customer", err)
	}
	if c.AgeBand, err = requireEnum(cMap, "age_band", model.ValidAgeBands); err != nil {
		return nil, prefixErr("customer", err)
	}
	if c.AccountAgeDays, err = requireInt64Min(cMap, "account_age_days", 0, "customer.account_age_days"); err != nil {
		return nil, err
	}
	if c.LastActiveDays, err = requireInt64Min(cMap, "last_active_days", 0, "customer.last_active_days"); err != nil {
		return nil, err
	}
	if c.AvgMonthlyOut, err = requireInt64Min(cMap, "avg_monthly_out", 0, "customer.avg_monthly_out"); err != nil {
		return nil, err
	}
	if c.HomeGeo, err = requireString(cMap, "home_geo"); err != nil {
		return nil, prefixErr("customer", err)
	}
	return c, nil
}

func parseCounterparty(cpMap map[string]any) (*model.Counterparty, error) {
	cp := &model.Counterparty{}
	var err error
	if cp.AccountID, err = requireNonEmptyString(cpMap, "account_id"); err != nil {
		return nil, prefixErr("counterparty", err)
	}
	if cp.Bank, err = requireString(cpMap, "bank"); err != nil {
		return nil, prefixErr("counterparty", err)
	}
	if cp.Name, err = requireString(cpMap, "name"); err != nil {
		return nil, prefixErr("counterparty", err)
	}
	cp.FirstSeen, cp.FirstSeenRaw, err = requireNullableDate(cpMap, "first_seen")
	if err != nil {
		return nil, prefixErr("counterparty", err)
	}
	return cp, nil
}

func parseSessionConfig(cfgMap map[string]any) (*model.SessionConfig, error) {
	cfg := &model.SessionConfig{}
	var err error
	if cfg.NightStart, _, err = requireTimestamp(cfgMap, "night_start"); err != nil {
		return nil, prefixErr("config", err)
	}
	if cfg.NightEnd, _, err = requireTimestamp(cfgMap, "night_end"); err != nil {
		return nil, prefixErr("config", err)
	}
	if cfg.HoldCapacityPerHour, err = requireInt64Min(cfgMap, "hold_capacity_per_hour", 0, "config.hold_capacity_per_hour"); err != nil {
		return nil, err
	}
	if cfg.GapTimeoutMS, err = requireInt64Min(cfgMap, "gap_timeout_ms", 0, "config.gap_timeout_ms"); err != nil {
		return nil, err
	}
	acctArr, err := requireArray(cfgMap, "accounts")
	if err != nil {
		return nil, prefixErr("config", err)
	}
	cfg.Accounts = make([]model.AccountConfig, 0, len(acctArr))
	for i, item := range acctArr {
		aMap, ok := item.(map[string]any)
		if !ok || aMap == nil {
			return nil, errInvalid(fmt.Sprintf("config.accounts[%d]", i), "must be an object")
		}
		var acct model.AccountConfig
		if acct.AccountID, err = requireNonEmptyString(aMap, "account_id"); err != nil {
			return nil, prefixErr(fmt.Sprintf("config.accounts[%d]", i), err)
		}
		if acct.CustomerID, err = requireNonEmptyString(aMap, "customer_id"); err != nil {
			return nil, prefixErr(fmt.Sprintf("config.accounts[%d]", i), err)
		}
		if acct.Balance, err = requireInt64Min(aMap, "balance", 0, fmt.Sprintf("config.accounts[%d].balance", i)); err != nil {
			return nil, err
		}
		cfg.Accounts = append(cfg.Accounts, acct)
	}
	rulesMap, err := requireObject(cfgMap, "rules")
	if err != nil {
		return nil, prefixErr("config", err)
	}
	rs, err := parseRuleSet(rulesMap, "config.rules")
	if err != nil {
		return nil, err
	}
	cfg.Rules = *rs
	return cfg, nil
}

func parseRuleSet(m map[string]any, prefix string) (*model.RawRuleSet, error) {
	rs := &model.RawRuleSet{}
	var err error
	if rs.Version, err = requireString(m, "version"); err != nil {
		return nil, prefixErr(prefix, err)
	}
	defMap, err := requireObject(m, "default")
	if err != nil {
		return nil, prefixErr(prefix, err)
	}
	if rs.Default.Decision, err = requireEnum(defMap, "decision", model.ValidRuleDecisions); err != nil {
		return nil, prefixErr(prefix+".default", err)
	}
	if rs.Default.Reason, err = requireEnum(defMap, "reason", model.ValidRuleReasons); err != nil {
		return nil, prefixErr(prefix+".default", err)
	}
	rulesArr, err := requireArray(m, "rules")
	if err != nil {
		return nil, prefixErr(prefix, err)
	}
	rs.Rules = make([]model.RawRule, 0, len(rulesArr))
	for i, item := range rulesArr {
		rMap, ok := item.(map[string]any)
		if !ok || rMap == nil {
			return nil, errInvalid(fmt.Sprintf("%s.rules[%d]", prefix, i), "must be an object")
		}
		var r model.RawRule
		if r.ID, err = requireNonEmptyString(rMap, "id"); err != nil {
			return nil, prefixErr(fmt.Sprintf("%s.rules[%d]", prefix, i), err)
		}
		if r.Priority, err = requireInt64(rMap, "priority", fmt.Sprintf("%s.rules[%d].priority", prefix, i)); err != nil {
			return nil, err
		}
		if r.Enabled, err = requireBool(rMap, "enabled"); err != nil {
			return nil, prefixErr(fmt.Sprintf("%s.rules[%d]", prefix, i), err)
		}
		if r.Text, err = requireString(rMap, "text"); err != nil {
			return nil, prefixErr(fmt.Sprintf("%s.rules[%d]", prefix, i), err)
		}
		rs.Rules = append(rs.Rules, r)
	}
	return rs, nil
}

func requireString(m map[string]any, key string) (string, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return "", errMissing(key)
	}
	s, ok := val.(string)
	if !ok {
		return "", errInvalid(key, "must be a string")
	}
	return s, nil
}

func requireNonEmptyString(m map[string]any, key string) (string, error) {
	s, err := requireString(m, key)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", errInvalid(key, "must not be empty")
	}
	return s, nil
}

func optionalString(m map[string]any, key string) (*string, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return nil, nil
	}
	s, ok := val.(string)
	if !ok {
		return nil, errInvalid(key, "must be a string or null")
	}
	return &s, nil
}

func requireBool(m map[string]any, key string) (bool, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return false, errMissing(key)
	}
	b, ok := val.(bool)
	if !ok {
		return false, errInvalid(key, "must be a boolean")
	}
	return b, nil
}

func requireObject(m map[string]any, key string) (map[string]any, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return nil, errMissing(key)
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, errInvalid(key, "must be a JSON object")
	}
	return obj, nil
}

func requireArray(m map[string]any, key string) ([]any, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return nil, errMissing(key)
	}
	arr, ok := val.([]any)
	if !ok || arr == nil {
		return nil, errInvalid(key, "must be a JSON array")
	}
	return arr, nil
}

func requireEnum(m map[string]any, key string, allowed map[string]bool) (string, error) {
	s, err := requireString(m, key)
	if err != nil {
		return "", err
	}
	if !allowed[s] {
		return "", errInvalid(key, fmt.Sprintf("unknown value %q", s))
	}
	return s, nil
}

func requireInt64(m map[string]any, key, fieldPath string) (int64, error) {
	val, exists := m[key]
	if !exists || val == nil {
		return 0, errMissing(fieldPath)
	}
	num, ok := val.(json.Number)
	if !ok {
		return 0, errInvalid(fieldPath, "must be an integer")
	}
	raw := num.String()
	if strings.ContainsAny(raw, ".eE") {
		return 0, errInvalid(fieldPath, "must be a whole integer")
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errInvalid(fieldPath, "invalid integer")
	}
	return parsed, nil
}

func requireInt64Min(m map[string]any, key string, minVal int64, fieldPath string) (int64, error) {
	v, err := requireInt64(m, key, fieldPath)
	if err != nil {
		return 0, err
	}
	if v < minVal {
		return 0, errInvalid(fieldPath, fmt.Sprintf("must be >= %d", minVal))
	}
	return v, nil
}

func requireTimestamp(m map[string]any, key string) (time.Time, string, error) {
	s, err := requireString(m, key)
	if err != nil {
		return time.Time{}, "", err
	}
	if len(s) != 25 || !strings.HasSuffix(s, "+06:00") {
		return time.Time{}, "", errInvalid(key, "must match YYYY-MM-DDTHH:MM:SS+06:00")
	}
	t, err := time.Parse("2006-01-02T15:04:05-07:00", s)
	if err != nil {
		return time.Time{}, "", errInvalid(key, "malformed timestamp")
	}
	return t.In(model.DhakaLoc), s, nil
}

func requireNullableDate(m map[string]any, key string) (*time.Time, *string, error) {
	val, exists := m[key]
	if !exists {
		return nil, nil, errMissing(key)
	}
	if val == nil {
		return nil, nil, nil
	}
	s, ok := val.(string)
	if !ok {
		return nil, nil, errInvalid(key, "must be a YYYY-MM-DD string or null")
	}
	if len(s) != 10 {
		return nil, nil, errInvalid(key, "must match YYYY-MM-DD")
	}
	t, err := time.ParseInLocation("2006-01-02", s, model.DhakaLoc)
	if err != nil {
		return nil, nil, errInvalid(key, "malformed date")
	}
	return &t, &s, nil
}

func prefixErr(prefix string, err error) error {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return &ValidationError{
			Code:    ve.Code,
			Message: prefix + "." + ve.Message,
		}
	}
	return err
}
