package registry

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf16"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

const apiTokenScheme = "shutter_api_"

// displayPrefixCharacters is how much of a generated token the audit record
// shows after the scheme marker.
const displayPrefixCharacters = 4

var accessKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_\-/+=.]{1,128}$`)

func invalid(message string) *Error { return &Error{Code: CodeInvalid, Message: message} }

func randomBytes(random io.Reader, count int) ([]byte, error) {
	buffer := make([]byte, count)
	if _, err := io.ReadFull(random, buffer); err != nil {
		return nil, errors.New("no randomness for a credential")
	}

	return buffer, nil
}

func createAPIToken(random io.Reader) (string, error) {
	secret, err := randomBytes(random, 32)
	if err != nil {
		return "", err
	}

	return apiTokenScheme + base64.RawURLEncoding.EncodeToString(secret), nil
}

// IsWellFormedAPIToken reports a token of 32 to 256 characters, counted as
// JavaScript counts them, which is the only shape the registry looks up.
func IsWellFormedAPIToken(token string) bool {
	length := schema.Length(token)

	return length >= 32 && length <= 256
}

func validateAPIToken(token string) error {
	if !IsWellFormedAPIToken(token) {
		return invalid("an API token must contain from 32 to 256 characters")
	}

	return nil
}

// APITokenHash is the stored form of an API token: the SHA-256 of its UTF-8
// bytes, in hex. See Postgres for what "the token" is when it arrives in a header.
func APITokenHash(token string) string {
	digest := sha256.Sum256([]byte(token))

	return hex.EncodeToString(digest[:])
}

// apiTokenDisplayPrefix is the only part of a token that reaches a plaintext
// column: the scheme marker and four characters of a generated token. A
// supplied token has no public part, so it gets a constant label.
func apiTokenDisplayPrefix(token string) string {
	if !strings.HasPrefix(token, apiTokenScheme) {
		return "supplied-token"
	}

	units := utf16.Encode([]rune(token))
	if end := len(apiTokenScheme) + displayPrefixCharacters; len(units) > end {
		units = units[:end]
	}

	return string(utf16.Decode(units))
}

func validateCapabilityKeyID(keyID string) error {
	if !protocol.IsKeyID(keyID) {
		return invalid("a Capability Key identifier is not valid")
	}

	return nil
}

func encodeCapabilityKey(key []byte) (string, error) {
	if len(key) != capabilityKeyBytes {
		return "", invalid("a Capability Key must contain 32 bytes")
	}

	return base64.RawURLEncoding.EncodeToString(key), nil
}

// isJSWhitespace reports the characters JavaScript's String.prototype.trim removes.
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}

	return r >= 0x2000 && r <= 0x200a
}

// trimLabel trims a label the way the Node Control's `label.trim()` does, so
// both store the same text for the same input.
func trimLabel(label string) string {
	return strings.TrimFunc(label, isJSWhitespace)
}
