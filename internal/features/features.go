package features

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"time"

	"ruet_nightwatch/internal/model"
	"ruet_nightwatch/internal/rules"
)

// LookupContext provides all session state needed to evaluate facts and features for an event.
type LookupContext struct {
	Event          *model.Event
	History        []*model.Event
	AccountBalance int64
	ConfirmedFraud map[string]bool
}

// ComputeResponseFacts computes all built-in facts and known f.* features referenced by enabled rules.
// event.* fields and unknown names are excluded per Problem Statement §8.2.
func ComputeResponseFacts(ctx LookupContext, referenced []string) map[string]any {
	out := make(map[string]any)
	for _, name := range referenced {
		if !rules.IsResponseFact(name) {
			continue
		}
		val, ok := ResolveFact(ctx, name)
		if !ok {
			out[name] = nil
		} else {
			out[name] = val
		}
	}
	return out
}

// ResolveFact computes any fact keyword (event.*, built-in fact, or f.* feature) for ctx.Event.
// Unknown keywords or unlisted feature windows return (nil, false).
func ResolveFact(ctx LookupContext, name string) (any, bool) {
	ev := ctx.Event
	if ev == nil {
		return nil, false
	}

	if strings.HasPrefix(name, "event.") {
		return resolveEventField(ev, strings.TrimPrefix(name, "event."))
	}

	switch name {
	// Built-in facts (Rule Language §2)
	case "account.balance":
		if !model.IsMoneyOut(ev.Type) {
			return nil, false
		}
		return ctx.AccountBalance, true

	case "txn.hour":
		if !model.IsMoneyOut(ev.Type) {
			return nil, false
		}
		return int64(ev.TS.In(model.DhakaLoc).Hour()), true

	case "txn.geo_is_home":
		if (ev.Type != model.EventTransfer && ev.Type != model.EventMFSCashout) || ev.Customer == nil {
			return nil, false
		}
		return ev.Geo == ev.Customer.HomeGeo, true

	case "txn.amount_pct_of_monthly_avg":
		if !model.IsMoneyOut(ev.Type) || ev.Customer == nil {
			return nil, false
		}
		denom := ev.Customer.AvgMonthlyOut
		if denom < 1 {
			denom = 1
		}
		num := new(big.Int).Mul(big.NewInt(ev.Amount), big.NewInt(100))
		q := new(big.Int).Quo(num, big.NewInt(denom))
		if q.IsInt64() {
			return q.Int64(), true
		}
		return q, true

	case "counterparty.is_new":
		if ev.Type != model.EventTransfer || ev.Counterparty == nil {
			return nil, false
		}
		return ev.Counterparty.FirstSeen == nil, true

	case "counterparty.first_seen_days":
		if ev.Type != model.EventTransfer || ev.Counterparty == nil || ev.Counterparty.FirstSeen == nil {
			return nil, false
		}
		tsD := ev.TS.In(model.DhakaLoc)
		tsDay := time.Date(tsD.Year(), tsD.Month(), tsD.Day(), 0, 0, 0, 0, time.UTC)
		fs := ev.Counterparty.FirstSeen
		fsDay := time.Date(fs.Year(), fs.Month(), fs.Day(), 0, 0, 0, 0, time.UTC)
		return int64(tsDay.Sub(fsDay) / (24 * time.Hour)), true

	case "counterparty.confirmed_fraud":
		if ev.Type != model.EventTransfer || ev.Counterparty == nil {
			return nil, false
		}
		if ctx.ConfirmedFraud == nil {
			return false, true
		}
		return ctx.ConfirmedFraud[ev.Counterparty.AccountID], true

	case "counterparty.mins_since_beneficiary_add":
		if ev.Type != model.EventTransfer || ev.Customer == nil || ev.Counterparty == nil {
			return nil, false
		}
		for i := len(ctx.History) - 1; i >= 0; i-- {
			p := ctx.History[i]
			if p.Type == model.EventBeneficiaryAdd &&
				p.Customer != nil && p.Customer.ID == ev.Customer.ID &&
				p.Beneficiary != nil && p.Beneficiary.AccountID == ev.Counterparty.AccountID {
				return minsSince(ev.TS, p.TS), true
			}
		}
		return nil, false
	}

	if !rules.KnownFeatures[name] {
		return nil, false
	}
	return resolveFeature(ctx, name)
}

func resolveEventField(ev *model.Event, path string) (any, bool) {
	if ev.Raw == nil || path == "" {
		return nil, false
	}
	parts := strings.Split(path, ".")
	var cur any = ev.Raw
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok || m == nil {
			return nil, false
		}
		v, exists := m[part]
		if !exists || v == nil {
			return nil, false
		}
		cur = v
	}
	if _, isMap := cur.(map[string]any); isMap {
		return cur, true
	}
	if num, ok := cur.(json.Number); ok {
		s := num.String()
		if !strings.ContainsAny(s, ".eE") {
			if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
				return iv, true
			}
			if bi, ok := new(big.Int).SetString(s, 10); ok {
				return bi, true
			}
		}
		return num, true
	}
	return cur, true
}

func resolveFeature(ctx LookupContext, name string) (any, bool) {
	ev := ctx.Event

	switch name {
	case "f.agents_90m":
		return distinctStringsInWindow(ctx, keyAccountID, 90, true,
			func(e *model.Event) (string, bool) {
				if e.Type == model.EventMFSCashout && e.AgentID != "" {
					return e.AgentID, true
				}
				return "", false
			})

	case "f.bills_20m":
		return countInWindow(ctx, keyAccountID, 20, false,
			func(e *model.Event) bool { return e.Type == model.EventBillPay })

	case "f.card_30m":
		return countInWindow(ctx, keyCardID, 30, false, isCardTxn)
	case "f.card_cnt_5m":
		return countInWindow(ctx, keyCardID, 5, false, isCardTxn)
	case "f.card_count_10m":
		return countInWindow(ctx, keyCardID, 10, false, isCardTxn)
	case "f.card_txn_15m":
		return countInWindow(ctx, keyCardID, 15, false, isCardTxn)

	case "f.card_max_120m":
		return maxAmountInWindow(ctx, keyCardID, 120, true, isCardTxn)
	case "f.card_max_30m":
		return maxAmountInWindow(ctx, keyCardID, 30, false, isCardTxn)

	case "f.cash_count_60m":
		return countInWindow(ctx, keyCustomerID, 60, false,
			func(e *model.Event) bool { return e.Type == model.EventMFSCashout })

	case "f.cash_max_45m":
		return maxAmountInWindow(ctx, keyAccountID, 45, false,
			func(e *model.Event) bool { return e.Type == model.EventMFSCashout })

	case "f.cashouts_10m":
		return countInWindow(ctx, keyAccountID, 10, false,
			func(e *model.Event) bool { return e.Type == model.EventMFSCashout })

	case "f.cp_senders_30m":
		return distinctStringsInWindow(ctx, keyCounterpartyID, 30, true, transferAccountID)

	case "f.cust_amt_60m":
		return sumAmountInWindow(ctx, keyCustomerID, 60, false,
			func(e *model.Event) bool {
				return (e.Type == model.EventTransfer || e.Type == model.EventLogin) && e.HasAmount
			})

	case "f.dev_big_60m":
		return countInWindow(ctx, keyDeviceID, 60, false,
			func(e *model.Event) bool {
				return (e.Type == model.EventTransfer || e.Type == model.EventMFSCashout) &&
					e.HasAmount && e.Amount >= 10000
			})

	case "f.dev_fail_30m":
		return countInWindow(ctx, keyDeviceID, 30, false, isFailedLogin)

	case "f.dev_people_60m":
		return distinctStringsInWindow(ctx, keyDeviceID, 60, false,
			func(e *model.Event) (string, bool) {
				if (e.Type == model.EventLogin || e.Type == model.EventTransfer) && e.Customer != nil && e.Customer.ID != "" {
					return e.Customer.ID, true
				}
				return "", false
			})

	case "f.devices_60m":
		return distinctStringsInWindow(ctx, keyCustomerID, 60, false,
			func(e *model.Event) (string, bool) {
				if e.Type == model.EventLogin && e.DeviceID != "" {
					return e.DeviceID, true
				}
				return "", false
			})

	case "f.failed_25m":
		return countInWindow(ctx, keyCustomerID, 25, false, isFailedLogin)
	case "f.failed_logins_20m":
		return countInWindow(ctx, keyCustomerID, 20, false, isFailedLogin)
	case "f.failed_logins_30m":
		return countInWindow(ctx, keyCustomerID, 30, false, isFailedLogin)
	case "f.failed_logins_45m":
		return countInWindow(ctx, keyCustomerID, 45, false, isFailedLogin)
	case "f.failed_logins_60m":
		return countInWindow(ctx, keyCustomerID, 60, false, isFailedLogin)

	case "f.last_memo":
		acct, ok := keyAccountID(ev)
		if !ok {
			return nil, false
		}
		for i := len(ctx.History) - 1; i >= 0; i-- {
			p := ctx.History[i]
			if p.Type == model.EventTransfer && p.AccountID == acct {
				if p.Memo == nil {
					return nil, false
				}
				return *p.Memo, true
			}
		}
		return nil, false

	case "f.last_out_memo":
		acct, ok := keyAccountID(ev)
		if !ok {
			return nil, false
		}
		for i := len(ctx.History) - 1; i >= 0; i-- {
			p := ctx.History[i]
			if (p.Type == model.EventTransfer || p.Type == model.EventMFSCashout) && p.AccountID == acct {
				if p.Memo == nil {
					return nil, false
				}
				return *p.Memo, true
			}
		}
		return nil, false

	case "f.last_reset_method":
		cid, ok := keyCustomerID(ev)
		if !ok {
			return nil, false
		}
		for i := len(ctx.History) - 1; i >= 0; i-- {
			p := ctx.History[i]
			if p.Type == model.EventPasswordReset && p.Customer != nil && p.Customer.ID == cid {
				if m, ok := p.Raw["method"].(string); ok {
					return m, true
				}
				return nil, false
			}
		}
		return nil, false

	case "f.mins_since_device_change":
		return minsSinceLatest(ctx, keyCustomerID,
			func(e *model.Event) bool { return e.Type == model.EventDeviceChange })

	case "f.mins_since_fail":
		return minsSinceLatest(ctx, keyCustomerID, isFailedLogin)

	case "f.mins_since_login":
		return minsSinceLatest(ctx, keyCustomerID, isSuccessfulLogin)

	case "f.mins_since_out":
		return minsSinceLatest(ctx, keyAccountID, isMoneyOutEvent)

	case "f.mins_since_reset":
		return minsSinceLatest(ctx, keyCustomerID,
			func(e *model.Event) bool { return e.Type == model.EventPasswordReset })

	case "f.mins_since_sim_swap":
		return minsSinceLatest(ctx, keyCustomerID,
			func(e *model.Event) bool { return e.Type == model.EventSimSwap })

	case "f.new_device":
		cid, ok := keyCustomerID(ev)
		if !ok {
			return nil, false
		}
		for i := len(ctx.History) - 1; i >= 0; i-- {
			p := ctx.History[i]
			if p.Type == model.EventDeviceChange && p.Customer != nil && p.Customer.ID == cid {
				if p.NewDeviceID == "" {
					return nil, false
				}
				return p.NewDeviceID, true
			}
		}
		return nil, false

	case "f.out_cnt_60m":
		return countInWindow(ctx, keyAccountID, 60, false, isMoneyOutEvent)
	case "f.out_count_10m":
		return countInWindow(ctx, keyAccountID, 10, false, isMoneyOutEvent)
	case "f.out_count_15m":
		return countInWindow(ctx, keyAccountID, 15, false, isMoneyOutEvent)
	case "f.out_count_20m":
		return countInWindow(ctx, keyAccountID, 20, false, isMoneyOutEvent)
	case "f.out_count_25m":
		return countInWindow(ctx, keyAccountID, 25, false, isMoneyOutEvent)
	case "f.out_count_30m":
		return countInWindow(ctx, keyAccountID, 30, false, isMoneyOutEvent)

	case "f.out_new_sum_90m":
		return sumAmountInWindow(ctx, keyAccountID, 90, false,
			func(e *model.Event) bool {
				return e.Type == model.EventTransfer && e.Counterparty != nil && e.Counterparty.FirstSeen == nil && e.HasAmount
			})

	case "f.out_sum_30m_inc":
		return sumAmountInWindow(ctx, keyAccountID, 30, true, isMoneyOutWithAmount)
	case "f.out_sum_15m":
		return sumAmountInWindow(ctx, keyAccountID, 15, false, isMoneyOutWithAmount)
	case "f.out_sum_30m":
		return sumAmountInWindow(ctx, keyAccountID, 30, false, isMoneyOutWithAmount)
	case "f.out_sum_60m":
		return sumAmountInWindow(ctx, keyAccountID, 60, false, isMoneyOutWithAmount)
	case "f.out_sum_90m":
		return sumAmountInWindow(ctx, keyAccountID, 90, false, isMoneyOutWithAmount)

	case "f.payers_60m":
		return distinctStringsInWindow(ctx, keyCounterpartyID, 60, false, transferAccountID)
	case "f.senders_15m":
		return distinctStringsInWindow(ctx, keyCounterpartyID, 15, true, transferAccountID)
	case "f.senders_to_cp_60m":
		return distinctStringsInWindow(ctx, keyCounterpartyID, 60, true, transferAccountID)

	case "f.small_card_10m":
		return countInWindow(ctx, keyCardID, 10, false,
			func(e *model.Event) bool {
				return e.Type == model.EventCardTxn && e.HasAmount && e.Amount <= 100
			})

	case "f.tr_max_60m":
		return maxAmountInWindow(ctx, keyAccountID, 60, false,
			func(e *model.Event) bool { return e.Type == model.EventTransfer })
	}

	return nil, false
}

type keyFn func(*model.Event) (string, bool)

func keyAccountID(e *model.Event) (string, bool) {
	if e == nil || e.AccountID == "" {
		return "", false
	}
	return e.AccountID, true
}

func keyCustomerID(e *model.Event) (string, bool) {
	if e == nil || e.Customer == nil || e.Customer.ID == "" {
		return "", false
	}
	return e.Customer.ID, true
}

func keyCardID(e *model.Event) (string, bool) {
	if e == nil || e.CardID == "" {
		return "", false
	}
	return e.CardID, true
}

func keyDeviceID(e *model.Event) (string, bool) {
	if e == nil || e.DeviceID == "" {
		return "", false
	}
	return e.DeviceID, true
}

func keyCounterpartyID(e *model.Event) (string, bool) {
	if e == nil || e.Counterparty == nil || e.Counterparty.AccountID == "" {
		return "", false
	}
	return e.Counterparty.AccountID, true
}

func isCardTxn(e *model.Event) bool {
	return e.Type == model.EventCardTxn
}

func isMoneyOutEvent(e *model.Event) bool {
	return model.IsMoneyOut(e.Type)
}

func isMoneyOutWithAmount(e *model.Event) bool {
	return model.IsMoneyOut(e.Type) && e.HasAmount
}

func isFailedLogin(e *model.Event) bool {
	return e.Type == model.EventLogin && e.Success != nil && !*e.Success
}

func isSuccessfulLogin(e *model.Event) bool {
	return e.Type == model.EventLogin && e.Success != nil && *e.Success
}

func transferAccountID(e *model.Event) (string, bool) {
	if e.Type == model.EventTransfer && e.AccountID != "" {
		return e.AccountID, true
	}
	return "", false
}

func inWindow(pastTS, curTS time.Time, mins int64) bool {
	winStart := curTS.Add(-time.Duration(mins) * time.Minute)
	return !pastTS.Before(winStart) && !pastTS.After(curTS)
}

func minsSince(curTS, pastTS time.Time) int64 {
	sec := int64(curTS.Sub(pastTS).Seconds())
	if sec < 0 {
		return 0
	}
	return sec / 60
}

func minsSinceLatest(ctx LookupContext, kf keyFn, pred func(*model.Event) bool) (any, bool) {
	curKey, ok := kf(ctx.Event)
	if !ok {
		return nil, false
	}
	for i := len(ctx.History) - 1; i >= 0; i-- {
		p := ctx.History[i]
		pk, ok := kf(p)
		if !ok || pk != curKey {
			continue
		}
		if pred(p) {
			return minsSince(ctx.Event.TS, p.TS), true
		}
	}
	return nil, false
}

func countInWindow(ctx LookupContext, kf keyFn, mins int64, includeCurrent bool, pred func(*model.Event) bool) (any, bool) {
	curKey, ok := kf(ctx.Event)
	if !ok {
		return nil, false
	}
	var count int64
	for _, p := range ctx.History {
		if !inWindow(p.TS, ctx.Event.TS, mins) {
			continue
		}
		pk, ok := kf(p)
		if !ok || pk != curKey {
			continue
		}
		if pred(p) {
			count++
		}
	}
	if includeCurrent && pred(ctx.Event) {
		count++
	}
	return count, true
}

func sumAmountInWindow(ctx LookupContext, kf keyFn, mins int64, includeCurrent bool, pred func(*model.Event) bool) (any, bool) {
	curKey, ok := kf(ctx.Event)
	if !ok {
		return nil, false
	}
	total := new(big.Int)
	for _, p := range ctx.History {
		if !inWindow(p.TS, ctx.Event.TS, mins) {
			continue
		}
		pk, ok := kf(p)
		if !ok || pk != curKey {
			continue
		}
		if pred(p) && p.HasAmount {
			total.Add(total, big.NewInt(p.Amount))
		}
	}
	if includeCurrent && pred(ctx.Event) && ctx.Event.HasAmount {
		total.Add(total, big.NewInt(ctx.Event.Amount))
	}
	if total.IsInt64() {
		return total.Int64(), true
	}
	return total, true
}

func maxAmountInWindow(ctx LookupContext, kf keyFn, mins int64, includeCurrent bool, pred func(*model.Event) bool) (any, bool) {
	curKey, ok := kf(ctx.Event)
	if !ok {
		return nil, false
	}
	var maxVal int64
	found := false
	for _, p := range ctx.History {
		if !inWindow(p.TS, ctx.Event.TS, mins) {
			continue
		}
		pk, ok := kf(p)
		if !ok || pk != curKey {
			continue
		}
		if pred(p) && p.HasAmount {
			if !found || p.Amount > maxVal {
				maxVal = p.Amount
				found = true
			}
		}
	}
	if includeCurrent && pred(ctx.Event) && ctx.Event.HasAmount {
		if !found || ctx.Event.Amount > maxVal {
			maxVal = ctx.Event.Amount
			found = true
		}
	}
	if !found {
		return nil, false
	}
	return maxVal, true
}

func distinctStringsInWindow(ctx LookupContext, kf keyFn, mins int64, includeCurrent bool, extract func(*model.Event) (string, bool)) (any, bool) {
	curKey, ok := kf(ctx.Event)
	if !ok {
		return nil, false
	}
	seen := make(map[string]struct{})
	for _, p := range ctx.History {
		if !inWindow(p.TS, ctx.Event.TS, mins) {
			continue
		}
		pk, ok := kf(p)
		if !ok || pk != curKey {
			continue
		}
		if v, ok := extract(p); ok {
			seen[v] = struct{}{}
		}
	}
	if includeCurrent {
		if v, ok := extract(ctx.Event); ok {
			seen[v] = struct{}{}
		}
	}
	return int64(len(seen)), true
}
