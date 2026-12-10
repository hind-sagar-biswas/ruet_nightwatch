package compiler

import (
	"regexp"
	"ruet_nightwatch/internal/model"
	"strconv"
	"strings"
)

var (
	reTrailingPeriod = regexp.MustCompile(`[.\s]+$`)
	reSimSwapLTE     = regexp.MustCompile(`(?i)^(?:the\s+)?(?:customer'?s|their)\s+(?:(?:latest\s+)?sim\s+swap\s+was|sim\s+was\s+swapped)\s+(-?\d+)\s+minutes?\s+ago\s+or\s+less$`)
	reSimSwapGTE     = regexp.MustCompile(`(?i)^(?:the\s+)?(?:customer'?s|their)\s+(?:(?:latest\s+)?sim\s+swap\s+was|sim\s+was\s+swapped)\s+(?:at\s+least\s+(-?\d+)|(-?\d+)\s+or\s+more)\s+minutes?\s+ago$`)
	reFailedLogins   = regexp.MustCompile(`(?i)^(?:the\s+)?customer\s+has\s+failed\s+to\s+log\s*in\s+(\d+)\s+or\s+more\s+times\s+in\s+the\s+(\d+)\s+minutes?\s+before\s+this\s+(?:event|one)$`)
	reOutCount       = regexp.MustCompile(`(?i)^(?:the|this)\s+account\s+(?:has\s+already\s+sent|already\s+made)\s+(?:at\s+least\s+(\d+)|(\d+)\s+or\s+more)\s+outgoing\s+payments?\s*\([^)]*\)\s*in\s+the\s+(\d+)\s+minutes?\s+before\s+this\s+(?:one|event)$`)
	rePayeeNeverPaid = regexp.MustCompile(`(?i)^(?:it'?s|this\s+is)\s+a\s+transfer\s+to\s+a\s+payee\s+(?:they|this\s+customer|the\s+customer)\s+(?:has|have)\s+never\s+paid\s+before$`)
	reCountPrefix    = regexp.MustCompile(`(?i)^(?:two|three|four|five|\d+)\s+things(?:\s+come\s+together)?:\s*(.+)$`)
	reQuotedStrings  = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)
	reExplicitNum    = regexp.MustCompile(`^the\s+number\s+(-?\d+)$`)
	reExplicitStr    = regexp.MustCompile(`^the\s+string\s+"((?:[^"\\]|\\.)*)"$`)
	reNumberUnit     = regexp.MustCompile(`^(-?\d+)(?:\s+(?:taka|minutes?|days?|times?))?$`)
)

// parseRuleDeterministic attempts to compile a §1.7 rule text without calling an LLM.
// Returns (body, true) only when the parse is unambiguous and passes ValidateCondition/ValidateOutcome.
func parseRuleDeterministic(text string) (compiledBody, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return compiledBody{}, false
	}

	condStr, outStr, ok := splitConditionAndOutcome(trimmed)
	if !ok {
		return compiledBody{}, false
	}

	out, stop, ok := parseOutcomeAndStop(outStr)
	if !ok {
		return compiledBody{}, false
	}
	if err := ValidateOutcome(out); err != nil {
		return compiledBody{}, false
	}

	cond, ok := parseCondition(condStr)
	if !ok {
		return compiledBody{}, false
	}
	if err := ValidateCondition(cond); err != nil {
		return compiledBody{}, false
	}

	return compiledBody{
		When: cond,
		Then: out,
		Stop: stop,
	}, true
}

func splitConditionAndOutcome(text string) (condStr string, outStr string, ok bool) {
	lower := strings.ToLower(text)

	// Form 1: "If <cond>, then <outcome>." or "If <cond>, <decision> it ..."
	if strings.HasPrefix(lower, "if ") {
		idx := findTopLevelKeyword(text[3:], ", then ")
		if idx >= 0 {
			return strings.TrimSpace(text[3 : 3+idx]), strings.TrimSpace(text[3+idx+7:]), true
		}
		idx = findTopLevelKeyword(text[3:], " then ")
		if idx >= 0 {
			return strings.TrimSpace(text[3 : 3+idx]), strings.TrimSpace(text[3+idx+6:]), true
		}
		for _, marker := range []string{", hold it", ", decline it", ", approve it"} {
			if idx = findTopLevelKeyword(text[3:], marker); idx >= 0 {
				return strings.TrimSpace(text[3 : 3+idx]), strings.TrimSpace(text[3+idx+2:]), true
			}
		}
		return "", "", false
	}

	// Form 2: "<outcome_part> when <cond>. <stop_sentence>"
	whenIdx := findTopLevelKeyword(text, " when ")
	if whenIdx > 0 {
		outPrefix := strings.TrimSpace(text[:whenIdx])
		rest := strings.TrimSpace(text[whenIdx+6:])
		// Split rest on sentence boundary outside quotes/parens for trailing stop sentence.
		condPart, stopPart := splitLastSentence(rest)
		if stopPart != "" {
			return condPart, outPrefix + ". " + stopPart, true
		}
		return condPart, outPrefix, true
	}

	return "", "", false
}

func splitLastSentence(s string) (string, string) {
	inQuote := false
	parenDepth := 0
	lastPeriod := -1
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && inQuote {
			i++
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch ch {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '.':
			if parenDepth == 0 && i < len(s)-1 {
				// Check if what follows looks like a stop sentence.
				after := strings.TrimSpace(s[i+1:])
				if after != "" {
					lastPeriod = i
				}
			}
		}
	}
	if lastPeriod < 0 {
		return strings.TrimSpace(reTrailingPeriod.ReplaceAllString(s, "")), ""
	}
	return strings.TrimSpace(s[:lastPeriod]), strings.TrimSpace(s[lastPeriod+1:])
}

func parseOutcomeAndStop(s string) (Outcome, bool, bool) {
	lower := strings.ToLower(strings.TrimSpace(s))

	var decision string
	switch {
	case strings.Contains(lower, "decline it") || strings.HasPrefix(lower, "decline "):
		decision = model.DecisionDecline
	case strings.Contains(lower, "hold it") || strings.HasPrefix(lower, "hold "):
		decision = model.DecisionHold
	case strings.Contains(lower, "approve it") || strings.HasPrefix(lower, "approve "):
		decision = model.DecisionApprove
	default:
		return Outcome{}, false, false
	}

	var reason string
	switch {
	case strings.Contains(lower, "account takeover"):
		reason = model.ReasonAccountTakeover
	case strings.Contains(lower, "mule activity"):
		reason = model.ReasonMuleActivity
	case strings.Contains(lower, "social engineering scam"):
		reason = model.ReasonSocialEngineering
	case strings.Contains(lower, "card testing"):
		reason = model.ReasonCardTesting
	case strings.Contains(lower, "dormant reactivation"):
		reason = model.ReasonDormantReactivation
	case strings.Contains(lower, "no fraud reason"):
		reason = model.ReasonNone
	default:
		return Outcome{}, false, false
	}

	freeze := strings.Contains(lower, "freeze the account")

	var stop bool
	switch {
	case strings.Contains(lower, "don't check any further rules") || strings.Contains(lower, "do not check any further rules"):
		stop = true
	case strings.Contains(lower, "keep checking the rest"):
		stop = false
	default:
		return Outcome{}, false, false
	}

	return Outcome{
		Decision: decision,
		Reason:   reason,
		Freeze:   freeze,
	}, stop, true
}

func parseCondition(raw string) (Condition, bool) {
	s := strings.TrimSpace(raw)
	s = reTrailingPeriod.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		return Condition{}, false
	}

	lower := strings.ToLower(s)

	// Empty all/any conditions (§1.7).
	if strings.HasPrefix(lower, "all of an empty list of conditions") {
		return Condition{All: []Condition{}}, true
	}
	if strings.HasPrefix(lower, "any of an empty list of conditions") {
		return Condition{Any: []Condition{}}, true
	}

	// Negation: "it is not the case that <cond>"
	// Refuse fast-path if bare top-level "and"/"or" appears inside the remainder without explicit grouping
	// (e.g., "it is not the case that A, and B" could mean (NOT A) AND B vs NOT(A AND B)).
	if strings.HasPrefix(lower, "it is not the case that ") {
		rest := strings.TrimSpace(s[len("it is not the case that "):])
		if hasAmbiguousTopLevelConjunction(rest) {
			return Condition{}, false
		}
		inner, ok := parseCondition(rest)
		if !ok {
			return Condition{}, false
		}
		return Condition{Not: &inner}, true
	}

	// Explicit list combinators: "all of these: ...", "any one of these: ...", "three things come together: ..."
	if strings.HasPrefix(lower, "all of these:") {
		items, ok := splitListItems(s[len("all of these:"):], "and")
		if !ok {
			return Condition{}, false
		}
		return parseChildren(items, true)
	}
	if strings.HasPrefix(lower, "any one of these:") {
		items, ok := splitListItems(s[len("any one of these:"):], "or")
		if !ok {
			return Condition{}, false
		}
		return parseChildren(items, false)
	}
	if strings.HasPrefix(lower, "any of these:") {
		items, ok := splitListItems(s[len("any of these:"):], "or")
		if !ok {
			return Condition{}, false
		}
		return parseChildren(items, false)
	}
	if m := reCountPrefix.FindStringSubmatch(s); len(m) == 2 {
		items, ok := splitListItems(m[1], "and")
		if !ok {
			return Condition{}, false
		}
		return parseChildren(items, true)
	}

	// Top-level "and" / "or" FIRST so outer connectors around "both ..." / "either ..." are split properly.
	andParts := splitTopLevelAndWithOnTop(s)
	if len(andParts) > 1 {
		return parseChildren(andParts, true)
	}

	orParts := splitTopLevelConjunction(s, "or")
	if len(orParts) > 1 {
		return parseChildren(orParts, false)
	}

	// "both A and B" / "either A or B" (only when the entire expression is a single group with no stray outer conjunction)
	if strings.HasPrefix(lower, "both ") {
		rest := s[5:]
		if parts := splitTopLevelConjunction(rest, "and"); len(parts) >= 2 && !hasTopLevelWordOutsidePairs(rest, "or") {
			return parseChildren(parts, true)
		}
		return Condition{}, false
	}
	if strings.HasPrefix(lower, "either ") {
		rest := s[7:]
		if parts := splitTopLevelConjunction(rest, "or"); len(parts) >= 2 && !hasTopLevelWordOutsidePairs(rest, "and") {
			return parseChildren(parts, false)
		}
		return Condition{}, false
	}

	return parseLeaf(s)
}

func parseChildren(items []string, isAll bool) (Condition, bool) {
	children := make([]Condition, 0, len(items))
	for _, item := range items {
		c, ok := parseCondition(item)
		if !ok {
			return Condition{}, false
		}
		children = append(children, c)
	}
	if isAll {
		return Condition{All: children}, true
	}
	return Condition{Any: children}, true
}

func splitListItems(s string, conj string) ([]string, bool) {
	parts := splitTopLevelConjunction(strings.TrimSpace(s), conj)
	if len(parts) == 0 {
		return nil, false
	}
	return parts, true
}

// splitTopLevelAndWithOnTop handles ", and on top of both of those " as a top-level AND separator
// in addition to ", and " and " and ", while respecting quotes, parens, and "both ... and ..." / "either ... or ...".
func splitTopLevelAndWithOnTop(s string) []string {
	// Normalize ", and on top of both of those " at top level first by replacing with a sentinel,
	// or simply scan top-level tokens.
	parts := splitTopLevelConjunction(s, "and")
	for i, p := range parts {
		lp := strings.ToLower(strings.TrimSpace(p))
		if strings.HasPrefix(lp, "on top of both of those ") {
			parts[i] = strings.TrimSpace(p[len("on top of both of those "):])
		} else if strings.HasPrefix(lp, "on top of that ") {
			parts[i] = strings.TrimSpace(p[len("on top of that "):])
		}
	}
	return parts
}

// splitTopLevelConjunction splits s on ", <conj> ", " <conj> ", or ", " (when <conj> is also present)
// while respecting quotes, parentheses, and nested "both ... and ..." / "either ... or ..." / "contains any of these".
func splitTopLevelConjunction(s string, conj string) []string {
	var parts []string
	inQuote := false
	parenDepth := 0
	eitherDepth := 0
	bothDepth := 0
	last := 0

	lower := strings.ToLower(s)
	n := len(s)

	for i := 0; i < n; i++ {
		ch := s[i]
		if ch == '\\' && inQuote {
			i++
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch ch {
		case '(':
			parenDepth++
			continue
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		}
		if parenDepth > 0 {
			continue
		}

		// Track "either " ... " or " and "both " ... " and " so we don't split inside them.
		if isWordAt(lower, i, "either") {
			eitherDepth++
		} else if isWordAt(lower, i, "both") {
			// Avoid counting "on top of both of those"
			if i == 0 || !strings.HasSuffix(lower[:i], "of ") {
				bothDepth++
			}
		}

		if bothDepth > 0 && isWordAt(lower, i, "and") {
			bothDepth--
			continue
		}
		if eitherDepth > 0 && isWordAt(lower, i, "or") && !isOperatorOr(" "+lower[i:]) {
			eitherDepth--
			continue
		}
		if eitherDepth > 0 || bothDepth > 0 {
			continue
		}

		// Check ", <conj> "
		sep1 := ", " + conj + " "
		if i+len(sep1) <= n && lower[i:i+len(sep1)] == sep1 {
			parts = append(parts, strings.TrimSpace(s[last:i]))
			i += len(sep1) - 1
			last = i + 1
			continue
		}

		// Check " <conj> "
		sep2 := " " + conj + " "
		if i+len(sep2) <= n && lower[i:i+len(sep2)] == sep2 {
			if conj == "or" && isOperatorOr(lower[i:]) {
				continue
			}
			parts = append(parts, strings.TrimSpace(s[last:i]))
			i += len(sep2) - 1
			last = i + 1
			continue
		}

		// Check ", " as list separator (only if not inside "contains any of these, ignoring case:")
		if i+2 <= n && lower[i:i+2] == ", " {
			if strings.HasPrefix(lower[i:], ", ignoring case:") {
				continue
			}
			// Only split on bare comma if the remaining text actually contains " <conj> " at some point,
			// or if we already split earlier.
			if len(parts) > 0 || strings.Contains(lower[i+2:], " "+conj+" ") {
				parts = append(parts, strings.TrimSpace(s[last:i]))
				i += 1
				last = i + 1
				continue
			}
		}
	}

	tail := strings.TrimSpace(s[last:])
	if tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

func isOperatorOr(restLower string) bool {
	return strings.HasPrefix(restLower, " or more") ||
		strings.HasPrefix(restLower, " or less") ||
		strings.HasPrefix(restLower, " or null") ||
		strings.HasPrefix(restLower, " or fewer")
}

func hasAmbiguousTopLevelConjunction(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if strings.HasPrefix(lower, "both ") ||
		strings.HasPrefix(lower, "either ") ||
		strings.HasPrefix(lower, "all of these:") ||
		strings.HasPrefix(lower, "any one of these:") ||
		strings.HasPrefix(lower, "any of these:") {
		return false
	}
	return hasTopLevelWordOutsidePairs(s, "and") || hasTopLevelWordOutsidePairs(s, "or")
}

func hasTopLevelWordOutsidePairs(s, target string) bool {
	lower := strings.ToLower(s)
	inQuote := false
	parenDepth := 0
	eitherDepth := 0
	bothDepth := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && inQuote {
			i++
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		if ch == '(' {
			parenDepth++
			continue
		}
		if ch == ')' && parenDepth > 0 {
			parenDepth--
			continue
		}
		if parenDepth > 0 {
			continue
		}
		if isWordAt(lower, i, "either") {
			eitherDepth++
			continue
		}
		if isWordAt(lower, i, "both") && (i == 0 || !strings.HasSuffix(lower[:i], "of ")) {
			bothDepth++
			continue
		}
		if bothDepth > 0 && isWordAt(lower, i, "and") {
			bothDepth--
			continue
		}
		if eitherDepth > 0 && isWordAt(lower, i, "or") && !isOperatorOr(" "+lower[i:]) {
			eitherDepth--
			continue
		}
		if eitherDepth == 0 && bothDepth == 0 && isWordAt(lower, i, target) {
			if target == "or" && isOperatorOr(" "+lower[i:]) {
				continue
			}
			return true
		}
	}
	return false
}

func isWordAt(lower string, i int, word string) bool {
	if i+len(word) > len(lower) {
		return false
	}
	if lower[i:i+len(word)] != word {
		return false
	}
	if i > 0 && isAlphaNum(lower[i-1]) {
		return false
	}
	if i+len(word) < len(lower) && isAlphaNum(lower[i+len(word)]) {
		return false
	}
	return true
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func findTopLevelKeyword(s, kw string) int {
	inQuote := false
	parenDepth := 0
	lower := strings.ToLower(s)
	kwLower := strings.ToLower(kw)
	for i := 0; i <= len(s)-len(kw); i++ {
		ch := s[i]
		if ch == '\\' && inQuote {
			i++
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		if ch == '(' {
			parenDepth++
			continue
		}
		if ch == ')' && parenDepth > 0 {
			parenDepth--
			continue
		}
		if parenDepth == 0 && lower[i:i+len(kwLower)] == kwLower {
			return i
		}
	}
	return -1
}

func parseLeaf(s string) (Condition, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Condition{}, false
	}

	// Idiomatic Night Watch §1.7 templates
	if rePayeeNeverPaid.MatchString(s) {
		return Condition{Fact: "counterparty.is_new", Op: OpEq, Value: true}, true
	}
	if m := reSimSwapLTE.FindStringSubmatch(s); len(m) == 2 {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err == nil {
			return Condition{Fact: "f.mins_since_sim_swap", Op: OpLte, Value: n}, true
		}
	}
	if m := reSimSwapGTE.FindStringSubmatch(s); len(m) == 3 {
		numStr := m[1]
		if numStr == "" {
			numStr = m[2]
		}
		if n, err := strconv.ParseInt(numStr, 10, 64); err == nil {
			return Condition{Fact: "f.mins_since_sim_swap", Op: OpGte, Value: n}, true
		}
	}
	if m := reFailedLogins.FindStringSubmatch(s); len(m) == 3 {
		cnt, err1 := strconv.ParseInt(m[1], 10, 64)
		win := m[2]
		if err1 == nil {
			fact := "f.failed_logins_" + win + "m"
			if win == "25" {
				fact = "f.failed_25m"
			}
			return Condition{Fact: fact, Op: OpGte, Value: cnt}, true
		}
	}
	if m := reOutCount.FindStringSubmatch(s); len(m) == 4 {
		cntStr := m[1]
		if cntStr == "" {
			cntStr = m[2]
		}
		cnt, err1 := strconv.ParseInt(cntStr, 10, 64)
		win := m[3]
		if err1 == nil {
			fact := "f.out_count_" + win + "m"
			if win == "60" {
				fact = "f.out_cnt_60m"
			}
			return Condition{Fact: fact, Op: OpGte, Value: cnt}, true
		}
	}

	// General <fact phrase> <op phrase> <value phrase>
	return parseGeneralLeaf(s)
}

func parseGeneralLeaf(s string) (Condition, bool) {
	lower := strings.ToLower(s)

	// 1. is_missing
	if strings.HasSuffix(lower, " is missing or null") {
		factPhrase := strings.TrimSpace(s[:len(s)-len(" is missing or null")])
		if fact, ok := resolveFactPhrase(factPhrase); ok {
			return Condition{Fact: fact, Op: OpIsMissing}, true
		}
		return Condition{}, false
	}

	// 2. contains_any
	if idx := strings.Index(lower, " contains any of these, ignoring case:"); idx > 0 {
		factPhrase := strings.TrimSpace(s[:idx])
		rest := strings.TrimSpace(s[idx+len(" contains any of these, ignoring case:"):])
		fact, ok := resolveFactPhrase(factPhrase)
		if !ok {
			return Condition{}, false
		}
		arr, ok := parseStringList(rest)
		if !ok {
			return Condition{}, false
		}
		return Condition{Fact: fact, Op: OpContainsAny, Value: arr}, true
	}

	// 3. in / not_in
	for _, pat := range []struct {
		marker string
		op     string
	}{
		{" is one of these:", OpIn},
		{" is one of ", OpIn},
		{" is none of these:", OpNotIn},
		{" is none of ", OpNotIn},
	} {
		if idx := strings.Index(lower, pat.marker); idx > 0 {
			factPhrase := strings.TrimSpace(s[:idx])
			rest := strings.TrimSpace(s[idx+len(pat.marker):])
			fact, ok := resolveFactPhrase(factPhrase)
			if !ok {
				return Condition{}, false
			}
			if strings.Contains(strings.ToLower(rest), "an empty list of values") {
				return Condition{Fact: fact, Op: pat.op, Value: []any{}}, true
			}
			arr, ok := parseValueList(rest)
			if !ok {
				return Condition{}, false
			}
			return Condition{Fact: fact, Op: pat.op, Value: arr}, true
		}
	}

	// 4. neq
	for _, marker := range []string{" is not equal to ", " is something other than "} {
		if idx := strings.Index(lower, marker); idx > 0 {
			factPhrase := strings.TrimSpace(s[:idx])
			rest := strings.TrimSpace(s[idx+len(marker):])
			fact, ok := resolveFactPhrase(factPhrase)
			if !ok {
				return Condition{}, false
			}
			val, ok := parseScalarValue(rest)
			if !ok {
				return Condition{}, false
			}
			return Condition{Fact: fact, Op: OpNeq, Value: val}, true
		}
	}

	// 5. gte / lte / gt / lt
	if idx := strings.Index(lower, " is at least "); idx > 0 {
		if fact, ok := resolveFactPhrase(strings.TrimSpace(s[:idx])); ok {
			if n, ok := parseWholeInt(strings.TrimSpace(s[idx+len(" is at least "):])); ok {
				return Condition{Fact: fact, Op: OpGte, Value: n}, true
			}
		}
	}
	if idx := strings.Index(lower, " is no more than "); idx > 0 {
		if fact, ok := resolveFactPhrase(strings.TrimSpace(s[:idx])); ok {
			if n, ok := parseWholeInt(strings.TrimSpace(s[idx+len(" is no more than "):])); ok {
				return Condition{Fact: fact, Op: OpLte, Value: n}, true
			}
		}
	}
	if idx := strings.Index(lower, " is more than "); idx > 0 {
		if fact, ok := resolveFactPhrase(strings.TrimSpace(s[:idx])); ok {
			if n, ok := parseWholeInt(strings.TrimSpace(s[idx+len(" is more than "):])); ok {
				return Condition{Fact: fact, Op: OpGt, Value: n}, true
			}
		}
	}
	if idx := strings.Index(lower, " is less than "); idx > 0 {
		if fact, ok := resolveFactPhrase(strings.TrimSpace(s[:idx])); ok {
			if n, ok := parseWholeInt(strings.TrimSpace(s[idx+len(" is less than "):])); ok {
				return Condition{Fact: fact, Op: OpLt, Value: n}, true
			}
		}
	}
	if strings.HasSuffix(lower, " or more") {
		body := strings.TrimSpace(s[:len(s)-len(" or more")])
		if idx := strings.LastIndex(strings.ToLower(body), " is "); idx > 0 {
			if fact, ok := resolveFactPhrase(strings.TrimSpace(body[:idx])); ok {
				if n, ok := parseWholeInt(strings.TrimSpace(body[idx+4:])); ok {
					return Condition{Fact: fact, Op: OpGte, Value: n}, true
				}
			}
		}
	}
	if strings.HasSuffix(lower, " or less") {
		body := strings.TrimSpace(s[:len(s)-len(" or less")])
		if idx := strings.LastIndex(strings.ToLower(body), " is "); idx > 0 {
			if fact, ok := resolveFactPhrase(strings.TrimSpace(body[:idx])); ok {
				if n, ok := parseWholeInt(strings.TrimSpace(body[idx+4:])); ok {
					return Condition{Fact: fact, Op: OpLte, Value: n}, true
				}
			}
		}
	}

	// 6. eq ("equals", "is equal to", "is")
	for _, marker := range []string{" is equal to ", " equals ", " is "} {
		if idx := strings.Index(lower, marker); idx > 0 {
			factPhrase := strings.TrimSpace(s[:idx])
			rest := strings.TrimSpace(s[idx+len(marker):])
			fact, ok := resolveFactPhrase(factPhrase)
			if !ok {
				return Condition{}, false
			}
			val, ok := parseScalarValue(rest)
			if !ok {
				return Condition{}, false
			}
			return Condition{Fact: fact, Op: OpEq, Value: val}, true
		}
	}

	return Condition{}, false
}

func resolveFactPhrase(phrase string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(phrase))
	p = strings.TrimPrefix(p, "the ")

	switch p {
	case "amount", "transaction amount", "payment amount":
		return "event.amount", true
	case "event type", "type of event":
		return "event.type", true
	case "memo", "transfer memo":
		return "event.memo", true
	case "rail", "transfer rail":
		return "event.rail", true
	case "entry mode", "card entry mode":
		return "event.entry_mode", true
	case "merchant category", "merchant's category":
		return "event.merchant.category", true
	case "merchant country", "merchant's country":
		return "event.merchant.country", true
	case "biller category":
		return "event.biller_category", true
	case "customer segment", "customer's segment":
		return "event.customer.segment", true
	case "customer age band", "customer's age band":
		return "event.customer.age_band", true
	case "customer's account age in days", "account age in days", "customer account age days":
		return "event.customer.account_age_days", true
	case "days since the customer was last active", "customer last active days":
		return "event.customer.last_active_days", true
	case "whether the payee is new", "payee is new", "counterparty is new":
		return "counterparty.is_new", true
	case "whether the payee is confirmed fraud", "payee is confirmed fraud", "counterparty is confirmed fraud":
		return "counterparty.confirmed_fraud", true
	case "whether the event is at home geo", "whether geo is home", "geo is home":
		return "txn.geo_is_home", true
	case "hour in dhaka", "transaction hour", "dhaka hour":
		return "txn.hour", true
	case "available balance", "account balance":
		return "account.balance", true
	case "minutes since sim swap", "minutes since the customer's sim swap", "minutes since latest sim swap":
		return "f.mins_since_sim_swap", true
	case "minutes since device change", "minutes since the customer's device change":
		return "f.mins_since_device_change", true
	case "minutes since password reset", "minutes since reset", "minutes since the customer's password reset":
		return "f.mins_since_reset", true
	case "minutes since login", "minutes since last login", "minutes since the customer's last login":
		return "f.mins_since_login", true
	case "minutes since failed login", "minutes since last failed login":
		return "f.mins_since_fail", true
	case "minutes since last outgoing payment", "minutes since outgoing payment":
		return "f.mins_since_out", true
	case "last password reset method", "latest password reset method":
		return "f.last_reset_method", true
	case "last memo", "latest transfer memo":
		return "f.last_memo", true
	case "last outgoing memo", "latest outgoing memo":
		return "f.last_out_memo", true
	case "new device", "latest new device":
		return "f.new_device", true

	// Built-in facts (§2)
	case "days since the customer first paid this payee", "days since payee was first seen", "counterparty first seen days":
		return "counterparty.first_seen_days", true
	case "minutes since the customer last added this payee as a beneficiary", "minutes since beneficiary add", "minutes since payee was added as a beneficiary":
		return "counterparty.mins_since_beneficiary_add", true
	case "amount as a percentage of the customer's average monthly outgoing amount", "amount percentage of monthly average", "percent of monthly average":
		return "txn.amount_pct_of_monthly_avg", true

	// Features (§2)
	case "number of different agents in the 90 minutes before this event", "distinct agents in the 90 minutes before this event", "distinct mfs agents in the 90 minutes before this event":
		return "f.agents_90m", true
	case "number of earlier bill payments in the 20 minutes before this event", "bill payments in the 20 minutes before this event":
		return "f.bills_20m", true
	case "number of earlier card payments in the 30 minutes before this event", "card payments in the 30 minutes before this event":
		return "f.card_30m", true
	case "number of earlier card payments in the 5 minutes before this event", "card payments in the 5 minutes before this event":
		return "f.card_cnt_5m", true
	case "number of earlier card payments in the 10 minutes before this event", "card payments in the 10 minutes before this event":
		return "f.card_count_10m", true
	case "number of earlier card payments in the 15 minutes before this event", "card payments in the 15 minutes before this event":
		return "f.card_txn_15m", true
	case "largest card payment amount in the 30 minutes before this event", "max card payment in the 30 minutes before this event":
		return "f.card_max_30m", true
	case "largest card payment amount in the 120 minutes before this event", "max card payment in the 120 minutes before this event":
		return "f.card_max_120m", true
	case "number of earlier small card payments in the 10 minutes before this event", "small card payments in the 10 minutes before this event":
		return "f.small_card_10m", true
	case "number of earlier mfs cash-outs by the customer in the 60 minutes before this event":
		return "f.cash_count_60m", true
	case "largest mfs cash-out amount in the 45 minutes before this event", "max mfs cash-out in the 45 minutes before this event":
		return "f.cash_max_45m", true
	case "number of earlier mfs cash-outs in the 10 minutes before this event", "mfs cash-outs in the 10 minutes before this event":
		return "f.cashouts_10m", true
	case "number of different senders to the payee in the 30 minutes before this event", "distinct senders to the payee in the 30 minutes before this event":
		return "f.cp_senders_30m", true
	case "number of different senders to the payee in the 15 minutes before this event", "distinct senders to the payee in the 15 minutes before this event":
		return "f.senders_15m", true
	case "number of different senders to the payee in the 60 minutes before this event", "distinct senders to the payee in the 60 minutes before this event":
		return "f.senders_to_cp_60m", true
	case "number of earlier payers to the payee in the 60 minutes before this event", "distinct earlier payers to the payee in the 60 minutes before this event":
		return "f.payers_60m", true
	case "sum of customer transfer and login amounts in the 60 minutes before this event":
		return "f.cust_amt_60m", true
	case "number of large transfers or mfs cash-outs on the same device in the 60 minutes before this event":
		return "f.dev_big_60m", true
	case "number of failed logins on the same device in the 30 minutes before this event":
		return "f.dev_fail_30m", true
	case "number of different customers on the same device in the 60 minutes before this event", "distinct customers on the same device in the 60 minutes before this event":
		return "f.dev_people_60m", true
	case "number of different devices used by the customer in the 60 minutes before this event", "distinct devices used by the customer in the 60 minutes before this event":
		return "f.devices_60m", true
	case "number of failed logins by the customer in the 25 minutes before this event":
		return "f.failed_25m", true
	case "sum of outgoing payments to new payees in the 90 minutes before this event":
		return "f.out_new_sum_90m", true
	case "total outgoing amount including this event in the 30 minutes before this event", "sum of outgoing payments including this event in the 30 minutes before this event":
		return "f.out_sum_30m_inc", true
	case "largest transfer amount in the 60 minutes before this event", "max transfer amount in the 60 minutes before this event":
		return "f.tr_max_60m", true
	}

	// Parameterized f.out_sum_{15|30|60|90}m
	for _, w := range []string{"15", "30", "60", "90"} {
		if p == "total outgoing amount in the "+w+" minutes before this event" ||
			p == "sum of outgoing payments in the "+w+" minutes before this event" ||
			p == "sum of earlier outgoing payments in the "+w+" minutes before this event" {
			return "f.out_sum_" + w + "m", true
		}
	}
	// Parameterized f.out_count_{10|15|20|25|30}m and f.out_cnt_60m
	for _, w := range []string{"10", "15", "20", "25", "30", "60"} {
		if p == "number of outgoing payments in the "+w+" minutes before this event" ||
			p == "number of earlier outgoing payments in the "+w+" minutes before this event" {
			if w == "60" {
				return "f.out_cnt_60m", true
			}
			return "f.out_count_" + w + "m", true
		}
	}
	// Parameterized f.failed_logins_{20|30|45|60}m
	for _, w := range []string{"20", "30", "45", "60"} {
		if p == "number of failed logins in the "+w+" minutes before this event" ||
			p == "number of failed logins by the customer in the "+w+" minutes before this event" {
			return "f.failed_logins_" + w + "m", true
		}
	}

	return "", false
}

func parseScalarValue(s string) (any, bool) {
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)

	if m := reExplicitNum.FindStringSubmatch(lower); len(m) == 2 {
		n, err := strconv.ParseInt(m[1], 10, 64)
		return n, err == nil
	}
	if m := reExplicitStr.FindStringSubmatch(s); len(m) == 2 {
		return unescapeQuoted(m[1]), true
	}
	if lower == "true" {
		return true, true
	}
	if lower == "false" {
		return false, true
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		return unescapeQuoted(s[1 : len(s)-1]), true
	}
	if n, ok := parseWholeInt(s); ok {
		return n, true
	}
	return nil, false
}

func parseWholeInt(s string) (int64, bool) {
	lower := strings.ToLower(strings.TrimSpace(s))
	m := reNumberUnit.FindStringSubmatch(lower)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

func parseStringList(s string) ([]any, bool) {
	if strings.Contains(strings.ToLower(s), "an empty list") {
		return []any{}, true
	}
	matches := reQuotedStrings.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil, false
	}
	out := make([]any, 0, len(matches))
	for _, m := range matches {
		out = append(out, unescapeQuoted(m[1]))
	}
	return out, true
}

func parseValueList(s string) ([]any, bool) {
	parts := splitTopLevelConjunction(s, "or")
	if len(parts) == 1 {
		parts = splitTopLevelConjunction(s, "and")
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		v, ok := parseScalarValue(p)
		if !ok {
			return nil, false
		}
		out = append(out, v)
	}
	return out, len(out) > 0
}

func unescapeQuoted(s string) string {
	s = strings.ReplaceAll(s, `\"`, `"`)
	s = strings.ReplaceAll(s, `\\`, `\`)
	return s
}
