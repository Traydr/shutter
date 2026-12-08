package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// ExecutorClaim is one claimed Preview Job attempt, as Control hands it out.
type ExecutorClaim struct {
	SpaceID              string
	SourceID             string
	Kind                 PreviewKind
	Locator              string
	OutputKey            string
	ProcessingToken      string
	ExecutionCycle       int64
	AttemptNumber        int64
	AllowedSourceOrigins []SourceOriginRule
}

// ErrClaimInvalid reports a claim body that is not the strict v1 shape.
var ErrClaimInvalid = errors.New("executor claim is invalid")

const maxSafeInteger = 1<<53 - 1

// strictObject decodes a JSON object whose keys are exactly a subset of
// allowed, matched case-sensitively, with no duplicates.
func strictObject(data []byte, allowed ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, ErrClaimInvalid
	}

	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, ErrClaimInvalid
		}

		key, isString := keyToken.(string)
		_, duplicate := fields[key]
		if !isString || duplicate || !contains(allowed, key) {
			return nil, ErrClaimInvalid
		}

		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, ErrClaimInvalid
		}
		fields[key] = value
	}

	if _, err := decoder.Token(); err != nil {
		return nil, ErrClaimInvalid
	}
	if decoder.More() {
		return nil, ErrClaimInvalid
	}

	return fields, nil
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}

	return false
}

func stringField(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}

	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}

	return value, true
}

func nonEmptyString(fields map[string]json.RawMessage, key string) (string, error) {
	value, ok := stringField(fields[key])
	if !ok || value == "" {
		return "", fmt.Errorf("%w: %s", ErrClaimInvalid, key)
	}

	return value, nil
}

// integer reads a JSON number that is a safe integer, the same values `z.int()` accepts.
func integer(fields map[string]json.RawMessage, key string) (int64, error) {
	raw := bytes.TrimSpace(fields[key])
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return 0, fmt.Errorf("%w: %s", ErrClaimInvalid, key)
	}

	var number float64
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, fmt.Errorf("%w: %s", ErrClaimInvalid, key)
	}
	if number != math.Trunc(number) || math.Abs(number) > maxSafeInteger {
		return 0, fmt.Errorf("%w: %s", ErrClaimInvalid, key)
	}

	return int64(number), nil
}

// surelyNotAnHTTPSOrigin reports an origin the TypeScript schema refuses too: one
// whose scheme is not https, or that carries credentials. Anything else this
// port cannot read (an IPv6 literal, a host that needs IDNA, shorthand IPv4) the
// WHATWG parser may well accept.
func surelyNotAnHTTPSOrigin(origin string) bool {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}

		return r
	}, origin)
	cleaned = strings.TrimFunc(cleaned, func(r rune) bool { return r <= 0x20 })

	const scheme = "https:"
	if len(cleaned) < len(scheme) || !strings.EqualFold(cleaned[:len(scheme)], scheme) {
		return true
	}

	rest, found := strings.CutPrefix(cleaned[len(scheme):], "//")
	if !found {
		return false
	}

	authority := rest
	if end := strings.IndexAny(rest, "/\\?#"); end >= 0 {
		authority = rest[:end]
	}

	at := strings.LastIndexByte(authority, '@')

	return at >= 0 && authority[:at] != "" && authority[:at] != ":"
}

// parseSourceOriginRule reads one rule. readable is false for a rule whose
// origin this port cannot be sure to read as the WHATWG parser does: the rule
// is then left out, so it allows nothing here, rather than failing a claim the
// TypeScript services accept.
func parseSourceOriginRule(raw json.RawMessage) (rule SourceOriginRule, readable bool, err error) {
	fields, err := strictObject(raw, "origin", "pathPrefix")
	if err != nil {
		return SourceOriginRule{}, false, err
	}

	originText, ok := stringField(fields["origin"])
	if !ok {
		return SourceOriginRule{}, false, ErrClaimInvalid
	}

	origin, readable := parseHTTPSURL(originText)
	if readable && (origin.path != "/" || origin.hasQuery && origin.query != "") {
		return SourceOriginRule{}, false, ErrClaimInvalid
	}
	if !readable && surelyNotAnHTTPSOrigin(originText) {
		return SourceOriginRule{}, false, ErrClaimInvalid
	}

	rule = SourceOriginRule{Origin: "https://" + origin.host}
	if rawPrefix, present := fields["pathPrefix"]; present {
		prefix, ok := stringField(rawPrefix)
		if !ok || !strings.HasPrefix(prefix, "/") || strings.ContainsAny(prefix, "?#,") {
			return SourceOriginRule{}, false, ErrClaimInvalid
		}
		if normalized := NormalizeSourceOriginPathPrefix(prefix); normalized != "/" {
			rule.PathPrefix = normalized
		}
	}

	return rule, readable, nil
}

func parseSourceOriginRules(raw json.RawMessage) ([]SourceOriginRule, error) {
	var entries []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &entries) != nil || len(entries) == 0 {
		return nil, fmt.Errorf("%w: allowedSourceOrigins", ErrClaimInvalid)
	}

	rules := make([]SourceOriginRule, 0, len(entries))
	seen := make(map[SourceOriginRule]struct{}, len(entries))
	for _, entry := range entries {
		rule, readable, err := parseSourceOriginRule(entry)
		if err != nil {
			return nil, fmt.Errorf("%w: allowedSourceOrigins", ErrClaimInvalid)
		}
		if !readable {
			continue
		}
		if _, duplicate := seen[rule]; duplicate {
			return nil, fmt.Errorf("%w: allowedSourceOrigins", ErrClaimInvalid)
		}

		seen[rule] = struct{}{}
		rules = append(rules, rule)
	}

	return rules, nil
}

// ParseExecutorClaim decodes Control's claim body. Like the TypeScript schema it
// is strict: a missing, mistyped, or unknown field fails the whole claim. The
// one difference is an allowed origin this port cannot read, which is dropped
// from AllowedSourceOrigins; a claim may therefore allow nothing.
func ParseExecutorClaim(body []byte) (ExecutorClaim, error) {
	fields, err := strictObject(
		body,
		"spaceId", "sourceId", "kind", "locator", "outputKey", "processingToken",
		"executionCycle", "attemptNumber", "allowedSourceOrigins",
	)
	if err != nil {
		return ExecutorClaim{}, err
	}

	var claim ExecutorClaim
	for key, target := range map[string]*string{
		"spaceId":         &claim.SpaceID,
		"sourceId":        &claim.SourceID,
		"locator":         &claim.Locator,
		"outputKey":       &claim.OutputKey,
		"processingToken": &claim.ProcessingToken,
	} {
		if *target, err = nonEmptyString(fields, key); err != nil {
			return ExecutorClaim{}, err
		}
	}

	kind, ok := stringField(fields["kind"])
	if !ok || kind != string(KindVideo) && kind != string(KindPDF) {
		return ExecutorClaim{}, fmt.Errorf("%w: kind", ErrClaimInvalid)
	}
	claim.Kind = PreviewKind(kind)

	if claim.ExecutionCycle, err = integer(fields, "executionCycle"); err != nil {
		return ExecutorClaim{}, err
	}
	if claim.AttemptNumber, err = integer(fields, "attemptNumber"); err != nil {
		return ExecutorClaim{}, err
	}
	if claim.AllowedSourceOrigins, err = parseSourceOriginRules(fields["allowedSourceOrigins"]); err != nil {
		return ExecutorClaim{}, err
	}

	return claim, nil
}
