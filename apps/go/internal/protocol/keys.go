package protocol

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
)

// Sizes of the pieces of a sealed capability envelope.
const (
	CapabilityMaxBytes           = 8 * 1024
	CapabilityKeyBytes           = 32
	CapabilityIVBytes            = 12
	CapabilityMaxLifetimeSeconds = 24 * 60 * 60
	SourceIDMaxBytes             = 512
)

var (
	base64URLPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	hexKeyPattern    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	keyIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// IsKeyID reports a well-formed Capability Key identifier.
func IsKeyID(value string) bool { return keyIDPattern.MatchString(value) }

// EncodeBase64URL writes bytes as unpadded base64url.
func EncodeBase64URL(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

// DecodeBase64URL reads canonical unpadded base64url: no padding, no other
// alphabet, and no stray bits in the last character.
func DecodeBase64URL(value string) ([]byte, error) {
	if !base64URLPattern.MatchString(value) {
		return nil, Refuse(CodeCapabilityMalformed, "binary components must be unpadded base64url")
	}

	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return nil, Refuse(CodeCapabilityMalformed, "binary component is not canonical base64url")
	}

	return decoded, nil
}

// DecodeCapabilityKey reads a 256-bit key written as 64 hex digits or as base64url.
func DecodeCapabilityKey(value string) ([]byte, error) {
	var key []byte
	if hexKeyPattern.MatchString(value) {
		decoded, err := hex.DecodeString(value)
		if err != nil {
			return nil, err
		}
		key = decoded
	} else {
		decoded, err := DecodeBase64URL(value)
		if err != nil {
			return nil, err
		}
		key = decoded
	}
	if len(key) != CapabilityKeyBytes {
		return nil, fmt.Errorf("capability key must decode to 32 bytes (got %d)", len(key))
	}

	return key, nil
}

// EncodeCapabilityKey writes a 256-bit key as base64url.
func EncodeCapabilityKey(key []byte) (string, error) {
	if len(key) != CapabilityKeyBytes {
		return "", fmt.Errorf("capability key must contain 32 bytes")
	}

	return EncodeBase64URL(key), nil
}
