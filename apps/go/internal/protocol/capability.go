package protocol

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf8"

	"shutter/internal/schema"
)

// CapabilityPurpose says what a Source Capability authorizes. It is part of the
// envelope's authenticated data, so a capability cannot be replayed on a route
// of another purpose.
type CapabilityPurpose string

const (
	PurposeImageSource    CapabilityPurpose = "image_source"
	PurposeSourceDelivery CapabilityPurpose = "source_delivery"
	PurposeMasterPreview  CapabilityPurpose = "master_preview"
	PurposePreviewJob     CapabilityPurpose = "preview_job"
)

// purposeFields says which optional claims a purpose carries. Every purpose
// carries exactly its own set: no more, no fewer.
type purposeFields struct {
	locator bool
	kind    bool
}

func fieldsOf(purpose CapabilityPurpose) (purposeFields, bool) {
	switch purpose {
	case PurposeImageSource, PurposeSourceDelivery:
		return purposeFields{locator: true}, true
	case PurposeMasterPreview:
		return purposeFields{kind: true}, true
	case PurposePreviewJob:
		return purposeFields{locator: true, kind: true}, true
	default:
		return purposeFields{}, false
	}
}

// SourceCapabilityClaims is the sealed content of a Source Capability.
type SourceCapabilityClaims struct {
	SpaceID  string
	SourceID string
	Purpose  CapabilityPurpose
	// IssuedAt and ExpiresAt are Unix seconds.
	IssuedAt  int64
	ExpiresAt int64
	// Locator is the Source Locator, exactly as it was sealed; "" for a purpose
	// that carries none.
	Locator string
	// Kind is the preview kind; "" for a purpose that carries none.
	Kind PreviewKind
}

// KeyLookup finds a Space's accepted Capability Key by its identifier.
type KeyLookup interface {
	Lookup(keyID string) ([]byte, bool)
}

// CapabilityKeyMap is a KeyLookup over a plain map.
type CapabilityKeyMap map[string][]byte

// Lookup returns the key with the identifier.
func (keys CapabilityKeyMap) Lookup(keyID string) ([]byte, bool) {
	key, found := keys[keyID]

	return key, found
}

// VerifyCapabilityOptions says what a route expects of the capability it was handed.
type VerifyCapabilityOptions struct {
	SpaceID         string
	ExpectedPurpose CapabilityPurpose
	Keys            KeyLookup
	// Now is the current time in Unix seconds.
	Now                  int64
	AllowedSourceOrigins []SourceOriginRule
	// ExpectedSourceID, when not nil, is the Source ID the route names.
	ExpectedSourceID *string
	// ExpectedKind, when not empty, is the preview kind the route names.
	ExpectedKind PreviewKind
}

// frameStrings length-prefixes each string, so no two lists frame to the same bytes.
func frameStrings(values ...string) []byte {
	var out bytes.Buffer
	for _, value := range values {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(value)))
		out.Write(length[:])
		out.WriteString(value)
	}

	return out.Bytes()
}

func capabilityAssociatedData(spaceID string, keyID string, purpose CapabilityPurpose) []byte {
	return frameStrings(Version, spaceID, keyID, string(purpose))
}

// claimsCandidate is a claim set before the per-purpose field set, lifetime,
// and locator rules have been enforced.
type claimsCandidate struct {
	spaceID    string
	sourceID   string
	purpose    string
	issuedAt   int64
	expiresAt  int64
	locator    string
	hasLocator bool
	kind       string
	hasKind    bool
}

func parseClaimsCandidate(value schema.Value) (claimsCandidate, error) {
	const times = "capability times must be integer Unix seconds"

	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "capability claims must be a JSON object with only the v1 claim fields")

	candidate := claimsCandidate{}
	candidate.spaceID = parse.String(fields.Get("space_id"), fields.At("space_id"), "Space ID must be a string")
	candidate.sourceID = parse.String(fields.Get("source_id"), fields.At("source_id"), "source ID must be a non-empty string")
	candidate.purpose = parse.String(fields.Get("purpose"), fields.At("purpose"), "purpose must be a string")
	candidate.issuedAt = parse.Int(fields.Get("iat"), fields.At("iat"), times)
	candidate.expiresAt = parse.Int(fields.Get("exp"), fields.At("exp"), times)
	candidate.locator, candidate.hasLocator = parse.OptionalString(fields.Get("locator"), fields.At("locator"), "locator must be a string")
	candidate.kind, candidate.hasKind = parse.OptionalString(fields.Get("kind"), fields.At("kind"), "preview kind must be video or pdf")
	fields.Strict()

	if issue := parse.Issue(); issue != nil {
		return claimsCandidate{}, Refuse(CodeClaimsInvalid, issue.Message)
	}

	return candidate, nil
}

func validateClaims(candidate claimsCandidate, options VerifyCapabilityOptions) (SourceCapabilityClaims, error) {
	fields, known := fieldsOf(options.ExpectedPurpose)
	if !known || candidate.hasLocator != fields.locator || candidate.hasKind != fields.kind {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "capability claims contain missing or unknown fields")
	}

	if candidate.spaceID != options.SpaceID {
		return SourceCapabilityClaims{}, Refuse(CodeSpaceMismatch, "capability Space does not match the route")
	}
	if candidate.purpose != string(options.ExpectedPurpose) {
		return SourceCapabilityClaims{}, Refuse(CodePurposeMismatch, "capability purpose does not match the route")
	}
	if candidate.sourceID == "" {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "source ID must be a non-empty string")
	}
	if len(candidate.sourceID) > SourceIDMaxBytes {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "source ID is too large")
	}
	if options.ExpectedSourceID != nil && candidate.sourceID != *options.ExpectedSourceID {
		return SourceCapabilityClaims{}, Refuse(CodeSourceMismatch, "capability Source ID does not match the route")
	}

	if candidate.issuedAt > options.Now {
		return SourceCapabilityClaims{}, Refuse(CodeCapabilityNotYetValid, "capability was issued in the future")
	}
	if candidate.expiresAt <= options.Now {
		return SourceCapabilityClaims{}, Refuse(CodeCapabilityExpired, "capability has expired")
	}
	if candidate.expiresAt <= candidate.issuedAt || candidate.expiresAt-candidate.issuedAt > CapabilityMaxLifetimeSeconds {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "capability lifetime is invalid")
	}

	if candidate.hasLocator {
		if len(candidate.locator) > SourceLocatorMaxBytes {
			return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "source locator is too large")
		}
		if _, err := ValidateSourceLocator(candidate.locator, options.AllowedSourceOrigins); err != nil {
			return SourceCapabilityClaims{}, Refuse(CodeLocatorNotAllowed, "source locator is not allowlisted")
		}
	}
	if candidate.hasKind {
		if candidate.kind != string(KindVideo) && candidate.kind != string(KindPDF) {
			return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "preview kind must be video or pdf")
		}
		if options.ExpectedKind != "" && candidate.kind != string(options.ExpectedKind) {
			return SourceCapabilityClaims{}, Refuse(CodeKindMismatch, "capability kind does not match the route")
		}
	}

	return SourceCapabilityClaims{
		SpaceID:   candidate.spaceID,
		SourceID:  candidate.sourceID,
		Purpose:   options.ExpectedPurpose,
		IssuedAt:  candidate.issuedAt,
		ExpiresAt: candidate.expiresAt,
		Locator:   candidate.locator,
		Kind:      PreviewKind(candidate.kind),
	}, nil
}

func capabilityCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != CapabilityKeyBytes {
		return nil, Refuse(CodeClaimsInvalid, "capability keys must be 256 bits")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

var errEnvelopeTooLarge = Refuse(CodeCapabilityTooLarge, "capability exceeds the v1 envelope limit")

// VerifySourceCapability opens a Source Capability and checks it against what
// the route expects. The error is a *Error whose code a route may answer with.
//
// The locator is checked with this port's URL parser, which accepts a strict
// subset of what the TypeScript services accept: a capability whose locator it
// cannot be sure to read the same way is refused as locator_not_allowed.
func VerifySourceCapability(token string, options VerifyCapabilityOptions) (SourceCapabilityClaims, error) {
	if schema.Length(token) > CapabilityMaxBytes {
		return SourceCapabilityClaims{}, errEnvelopeTooLarge
	}

	parts := strings.Split(token, ".")
	if len(parts) != 4 {
		return SourceCapabilityClaims{}, Refuse(CodeCapabilityMalformed, "capability envelope must contain four segments")
	}
	version, keyID, encodedIV, encodedCiphertext := parts[0], parts[1], parts[2], parts[3]
	if version != Version {
		return SourceCapabilityClaims{}, Refuse(CodeUnknownVersion, "capability version is not supported")
	}
	if !IsKeyID(keyID) {
		return SourceCapabilityClaims{}, Refuse(CodeCapabilityMalformed, "key ID is not a valid envelope segment")
	}

	var key []byte
	found := false
	if options.Keys != nil {
		key, found = options.Keys.Lookup(keyID)
	}
	if !found {
		return SourceCapabilityClaims{}, Refuse(CodeUnknownKey, "capability key is not active")
	}

	iv, err := DecodeBase64URL(encodedIV)
	if err != nil {
		return SourceCapabilityClaims{}, err
	}
	if len(iv) != CapabilityIVBytes {
		return SourceCapabilityClaims{}, Refuse(CodeCapabilityMalformed, "capability IV must be 96 bits")
	}
	ciphertext, err := DecodeBase64URL(encodedCiphertext)
	if err != nil {
		return SourceCapabilityClaims{}, err
	}

	sealed, err := capabilityCipher(key)
	if err != nil {
		return SourceCapabilityClaims{}, err
	}
	plaintext, err := sealed.Open(nil, iv, ciphertext, capabilityAssociatedData(options.SpaceID, keyID, options.ExpectedPurpose))
	if err != nil {
		return SourceCapabilityClaims{}, Refuse(CodeAuthenticationFailed, "capability authentication failed")
	}

	// A fatal UTF-8 decode, which also drops a leading byte order mark.
	plaintext = bytes.TrimPrefix(plaintext, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(plaintext) {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "capability plaintext is not valid UTF-8 JSON")
	}
	document, err := schema.Decode(plaintext)
	if err != nil {
		return SourceCapabilityClaims{}, Refuse(CodeClaimsInvalid, "capability plaintext is not valid UTF-8 JSON")
	}

	candidate, err := parseClaimsCandidate(document)
	if err != nil {
		return SourceCapabilityClaims{}, err
	}

	return validateClaims(candidate, options)
}

// canonicalClaimsJSON is the one byte sequence a claim set is sealed as.
func canonicalClaimsJSON(claims SourceCapabilityClaims) ([]byte, error) {
	type common struct {
		SpaceID   string            `json:"space_id"`
		SourceID  string            `json:"source_id"`
		Purpose   CapabilityPurpose `json:"purpose"`
		IssuedAt  int64             `json:"iat"`
		ExpiresAt int64             `json:"exp"`
	}
	shared := common{claims.SpaceID, claims.SourceID, claims.Purpose, claims.IssuedAt, claims.ExpiresAt}

	switch claims.Purpose {
	case PurposeMasterPreview:
		return MarshalJS(struct {
			common
			Kind PreviewKind `json:"kind"`
		}{shared, claims.Kind})
	case PurposePreviewJob:
		return MarshalJS(struct {
			common
			Kind    PreviewKind `json:"kind"`
			Locator string      `json:"locator"`
		}{shared, claims.Kind, claims.Locator})
	default:
		return MarshalJS(struct {
			common
			Locator string `json:"locator"`
		}{shared, claims.Locator})
	}
}

// IssueSourceCapability seals a claim set under a Capability Key with a fresh IV.
func IssueSourceCapability(claims SourceCapabilityClaims, keyID string, key []byte) (string, error) {
	iv := make([]byte, CapabilityIVBytes)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}

	return IssueSourceCapabilityWithIV(claims, keyID, key, iv)
}

// IssueSourceCapabilityWithIV seals a claim set with a caller-chosen IV. Only
// tests and fixtures choose one; an IV must never repeat under a key.
//
// Issuance applies the same strict field, lifetime, and locator checks as
// verification. An empty Locator or Kind counts as absent, so a purpose that
// needs one and gets "" is refused as claims_invalid.
func IssueSourceCapabilityWithIV(claims SourceCapabilityClaims, keyID string, key []byte, iv []byte) (string, error) {
	if !IsKeyID(keyID) {
		return "", Refuse(CodeCapabilityMalformed, "key ID is not a valid envelope segment")
	}
	if len(iv) != CapabilityIVBytes {
		return "", Refuse(CodeClaimsInvalid, "AES-GCM IV must be 96 bits")
	}

	fields, _ := fieldsOf(claims.Purpose)
	var allowed []SourceOriginRule
	if fields.locator {
		origin := "https://invalid.shutter.invalid"
		if parsed, ok := parseHTTPSURL(claims.Locator); ok {
			origin = "https://" + parsed.host
		}
		allowed = []SourceOriginRule{{Origin: origin}}
	}

	candidate := claimsCandidate{
		spaceID:    claims.SpaceID,
		sourceID:   claims.SourceID,
		purpose:    string(claims.Purpose),
		issuedAt:   claims.IssuedAt,
		expiresAt:  claims.ExpiresAt,
		locator:    claims.Locator,
		hasLocator: claims.Locator != "",
		kind:       string(claims.Kind),
		hasKind:    claims.Kind != "",
	}
	if _, err := validateClaims(candidate, VerifyCapabilityOptions{
		SpaceID:              claims.SpaceID,
		ExpectedPurpose:      claims.Purpose,
		Now:                  claims.IssuedAt,
		AllowedSourceOrigins: allowed,
	}); err != nil {
		return "", err
	}

	sealed, err := capabilityCipher(key)
	if err != nil {
		return "", err
	}
	plaintext, err := canonicalClaimsJSON(claims)
	if err != nil {
		return "", err
	}
	ciphertext := sealed.Seal(nil, iv, plaintext, capabilityAssociatedData(claims.SpaceID, keyID, claims.Purpose))

	token := Version + "." + keyID + "." + EncodeBase64URL(iv) + "." + EncodeBase64URL(ciphertext)
	if len(token) > CapabilityMaxBytes {
		return "", errEnvelopeTooLarge
	}

	return token, nil
}

// CodeOf returns the protocol code of an error from this package, and false
// for any other error.
func CodeOf(err error) (ErrorCode, bool) {
	var refused *Error
	if errors.As(err, &refused) {
		return refused.Code, true
	}

	return "", false
}
