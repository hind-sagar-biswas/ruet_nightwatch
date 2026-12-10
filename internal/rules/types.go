package rules

import (
	"sort"
	"strings"

	"ruet_nightwatch/internal/model"
)

// Condition represents either a leaf comparison or a boolean combinator (all, any, not).
type Condition struct {
	Fact  string      `json:"fact,omitempty"`
	Op    string      `json:"op,omitempty"`
	Value any         `json:"value,omitempty"`
	All   []Condition `json:"all,omitempty"`
	Any   []Condition `json:"any,omitempty"`
	Not   *Condition  `json:"not,omitempty"`
}

// Outcome describes the action taken when a rule matches.
type Outcome struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Freeze   bool   `json:"freeze,omitempty"`
}

// Rule represents a single compiled fraud rule.
type Rule struct {
	ID       string    `json:"id"`
	Priority int64     `json:"priority"`
	Enabled  bool      `json:"enabled"`
	When     Condition `json:"when"`
	Then     Outcome   `json:"then"`
	Stop     bool      `json:"stop"`
}

// RuleSet represents the active compiled ruleset for a session.
type RuleSet struct {
	Version string            `json:"version"`
	Default model.RuleDefault `json:"default"`
	Rules   []Rule            `json:"rules"`
}

// EnabledSorted returns enabled rules ordered by (Priority ASC, ID ASC code-point).
func (rs *RuleSet) EnabledSorted() []Rule {
	if rs == nil {
		return nil
	}
	out := make([]Rule, 0, len(rs.Rules))
	for _, r := range rs.Rules {
		if r.Enabled {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ReferencedFacts returns a deduplicated slice of all fact names referenced by enabled rules.
func (rs *RuleSet) ReferencedFacts() []string {
	if rs == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	var walk func(c Condition)
	walk = func(c Condition) {
		if c.Fact != "" {
			if _, ok := seen[c.Fact]; !ok {
				seen[c.Fact] = struct{}{}
				out = append(out, c.Fact)
			}
		}
		for _, child := range c.All {
			walk(child)
		}
		for _, child := range c.Any {
			walk(child)
		}
		if c.Not != nil {
			walk(*c.Not)
		}
	}
	for _, r := range rs.Rules {
		if !r.Enabled {
			continue
		}
		walk(r.When)
	}
	return out
}

// KnownBuiltinFacts lists all 8 built-in facts in Rule Language §2.
var KnownBuiltinFacts = map[string]bool{
	"account.balance":                        true,
	"txn.hour":                               true,
	"txn.geo_is_home":                        true,
	"txn.amount_pct_of_monthly_avg":          true,
	"counterparty.is_new":                    true,
	"counterparty.first_seen_days":           true,
	"counterparty.confirmed_fraud":           true,
	"counterparty.mins_since_beneficiary_add": true,
}

// KnownFeatures lists every f.* feature defined in Rule Language §2.
var KnownFeatures = map[string]bool{
	"f.agents_90m":               true,
	"f.bills_20m":                true,
	"f.card_30m":                 true,
	"f.card_cnt_5m":              true,
	"f.card_count_10m":           true,
	"f.card_max_120m":            true,
	"f.card_max_30m":             true,
	"f.card_txn_15m":             true,
	"f.cash_count_60m":           true,
	"f.cash_max_45m":             true,
	"f.cashouts_10m":             true,
	"f.cp_senders_30m":           true,
	"f.cust_amt_60m":             true,
	"f.dev_big_60m":              true,
	"f.dev_fail_30m":             true,
	"f.dev_people_60m":           true,
	"f.devices_60m":              true,
	"f.failed_25m":               true,
	"f.failed_logins_20m":        true,
	"f.failed_logins_30m":        true,
	"f.failed_logins_45m":        true,
	"f.failed_logins_60m":        true,
	"f.last_memo":                true,
	"f.last_out_memo":            true,
	"f.last_reset_method":        true,
	"f.mins_since_device_change": true,
	"f.mins_since_fail":          true,
	"f.mins_since_login":         true,
	"f.mins_since_out":           true,
	"f.mins_since_reset":         true,
	"f.mins_since_sim_swap":      true,
	"f.new_device":               true,
	"f.out_cnt_60m":              true,
	"f.out_count_10m":            true,
	"f.out_count_15m":            true,
	"f.out_count_20m":            true,
	"f.out_count_25m":            true,
	"f.out_count_30m":            true,
	"f.out_new_sum_90m":          true,
	"f.out_sum_30m_inc":          true,
	"f.out_sum_15m":              true,
	"f.out_sum_30m":              true,
	"f.out_sum_60m":              true,
	"f.out_sum_90m":              true,
	"f.payers_60m":               true,
	"f.senders_15m":              true,
	"f.senders_to_cp_60m":        true,
	"f.small_card_10m":           true,
	"f.tr_max_60m":               true,
}

// IsResponseFact reports whether name is a built-in fact or known f.* feature (never event.*).
func IsResponseFact(name string) bool {
	if strings.HasPrefix(name, "event.") {
		return false
	}
	return KnownBuiltinFacts[name] || KnownFeatures[name]
}
