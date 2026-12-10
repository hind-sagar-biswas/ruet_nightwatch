package model

import "time"

// Event type constants defined in Night Watch Problem Statement §7.3.
const (
	EventSessionStart   = "SESSION_START"
	EventSessionEnd     = "SESSION_END"
	EventRulesUpdate    = "RULES_UPDATE"
	EventLogin          = "LOGIN"
	EventDeviceChange   = "DEVICE_CHANGE"
	EventSimSwap        = "SIM_SWAP"
	EventPasswordReset  = "PASSWORD_RESET"
	EventBeneficiaryAdd = "BENEFICIARY_ADD"
	EventAnalystVerdict = "ANALYST_VERDICT"
	EventSalaryCredit   = "SALARY_CREDIT"
	EventRemittanceIn   = "REMITTANCE_IN"
	EventTransfer       = "TRANSFER"
	EventMFSCashout     = "MFS_CASHOUT"
	EventCardTxn        = "CARD_TXN"
	EventBillPay        = "BILL_PAY"
)

// Error codes returned with HTTP 400 / 409 / 422.
const (
	ErrMalformedJSON     = "MALFORMED_JSON"
	ErrMissingField      = "MISSING_FIELD"
	ErrInvalidField      = "INVALID_FIELD"
	ErrUnknownType       = "UNKNOWN_TYPE"
	ErrUnknownSession    = "UNKNOWN_SESSION"
	ErrUnknownAccount    = "UNKNOWN_ACCOUNT"
	ErrPayloadMismatch   = "PAYLOAD_MISMATCH"
	ErrStaleSeq          = "STALE_SEQ"
	ErrCompilationFailed = "COMPILATION_FAILED"
)

// Decisions and reason codes.
const (
	DecisionApprove = "APPROVE"
	DecisionHold    = "HOLD"
	DecisionDecline = "DECLINE"
	DecisionAck     = "ACK"

	ReasonNone                 = "NONE"
	ReasonAccountTakeover      = "ACCOUNT_TAKEOVER"
	ReasonMuleActivity         = "MULE_ACTIVITY"
	ReasonSocialEngineering    = "SOCIAL_ENGINEERING_SCAM"
	ReasonCardTesting          = "CARD_TESTING"
	ReasonDormantReactivation  = "DORMANT_REACTIVATION"
	ReasonAccountFrozen        = "ACCOUNT_FROZEN"
	ReasonInsufficientFunds    = "INSUFFICIENT_FUNDS"
	ReasonHoldCapacityExceeded = "HOLD_CAPACITY_EXCEEDED"
)

// ValidEventTypes contains all 15 valid event types.
var ValidEventTypes = map[string]bool{
	EventSessionStart:   true,
	EventSessionEnd:     true,
	EventRulesUpdate:    true,
	EventLogin:          true,
	EventDeviceChange:   true,
	EventSimSwap:        true,
	EventPasswordReset:  true,
	EventBeneficiaryAdd: true,
	EventAnalystVerdict: true,
	EventSalaryCredit:   true,
	EventRemittanceIn:   true,
	EventTransfer:       true,
	EventMFSCashout:     true,
	EventCardTxn:        true,
	EventBillPay:        true,
}

var ValidRails = map[string]bool{
	"NPSB":     true,
	"BEFTN":    true,
	"RTGS":     true,
	"INTERNAL": true,
}

var ValidEntryModes = map[string]bool{
	"ONLINE": true,
	"POS":    true,
}

var ValidVerdicts = map[string]bool{
	"FRAUD": true,
	"LEGIT": true,
}

var ValidSegments = map[string]bool{
	"STUDENT":      true,
	"SALARIED":     true,
	"BUSINESS":     true,
	"ELDERLY":      true,
	"EXPAT_FAMILY": true,
	"GENERAL":      true,
}

var ValidAgeBands = map[string]bool{
	"18-25": true,
	"26-35": true,
	"36-45": true,
	"46-59": true,
	"60+":   true,
}

var ValidRuleDecisions = map[string]bool{
	DecisionApprove: true,
	DecisionHold:    true,
	DecisionDecline: true,
}

var ValidRuleReasons = map[string]bool{
	ReasonAccountTakeover:     true,
	ReasonMuleActivity:        true,
	ReasonSocialEngineering:   true,
	ReasonCardTesting:         true,
	ReasonDormantReactivation: true,
	ReasonNone:                true,
}

// DhakaLoc is Bangladesh Standard Time (UTC+06:00).
var DhakaLoc = time.FixedZone("Asia/Dhaka", 6*3600)

// IsMoneyIn reports whether the event type brings money into an account.
func IsMoneyIn(eventType string) bool {
	return eventType == EventSalaryCredit || eventType == EventRemittanceIn
}

// IsMoneyOut reports whether the event type takes money out of an account.
func IsMoneyOut(eventType string) bool {
	switch eventType {
	case EventTransfer, EventMFSCashout, EventCardTxn, EventBillPay:
		return true
	default:
		return false
	}
}

// IsMoneyEvent reports whether the event type is any money event (in or out).
func IsMoneyEvent(eventType string) bool {
	return IsMoneyIn(eventType) || IsMoneyOut(eventType)
}

// Event represents a validated incoming request event.
type Event struct {
	SessionID  string
	Seq        int64
	Type       string
	TS         time.Time
	TSRaw      string
	ReceivedAt time.Time

	Customer     *Customer
	AccountID    string
	Amount       int64
	HasAmount    bool
	Rail         string
	DeviceID     string
	Geo          string
	Memo         *string
	AgentID      string
	CardID       string
	EntryMode    string
	BillerCat    string
	Source       string
	SourceCountry string
	Success      *bool
	OldDeviceID  string
	NewDeviceID  string
	Method       string
	RefSeq       int64
	Verdict      string

	Counterparty *Counterparty
	Beneficiary  *Beneficiary
	Merchant     *Merchant
	Config       *SessionConfig
	Rules        *RawRuleSet

	// Raw holds the decoded JSON object with json.Number values for event.* lookups.
	Raw map[string]any
	// CanonicalPayload holds deterministically serialized JSON bytes for idempotency checks.
	CanonicalPayload []byte
}

type Customer struct {
	ID             string
	Segment        string
	AgeBand        string
	AccountAgeDays int64
	LastActiveDays int64
	AvgMonthlyOut  int64
	HomeGeo        string
}

type Counterparty struct {
	AccountID    string
	Bank         string
	Name         string
	FirstSeen    *time.Time
	FirstSeenRaw *string
}

type Beneficiary struct {
	AccountID string
	Bank      string
	Name      string
}

type Merchant struct {
	ID       string
	Category string
	Country  string
}

type SessionConfig struct {
	NightStart          time.Time
	NightEnd            time.Time
	HoldCapacityPerHour int64
	GapTimeoutMS        int64
	Accounts            []AccountConfig
	Rules               RawRuleSet
}

type AccountConfig struct {
	AccountID  string
	CustomerID string
	Balance    int64
}

type RawRuleSet struct {
	Version string      `json:"version"`
	Default RuleDefault `json:"default"`
	Rules   []RawRule   `json:"rules"`
}

type RuleDefault struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

type RawRule struct {
	ID       string `json:"id"`
	Priority int64  `json:"priority"`
	Enabled  bool   `json:"enabled"`
	Text     string `json:"text"`
}

type Action struct {
	Type      string `json:"type"`
	AccountID string `json:"account_id"`
}

type DecisionResponse struct {
	Decision     string          `json:"decision"`
	ReasonCodes  []string        `json:"reason_codes"`
	MatchedRules []string        `json:"matched_rules"`
	Actions      []Action        `json:"actions"`
	BalanceAfter *int64          `json:"balance_after,omitempty"`
	Facts        *map[string]any `json:"facts,omitempty"`
	Explanation  string          `json:"explanation,omitempty"`
}
