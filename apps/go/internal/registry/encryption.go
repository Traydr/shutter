package registry

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
)

const (
	encryptionKeyBytes = 32
	nonceBytes         = 12
	tagBytes           = 16
	capabilityKeyBytes = 32
)

var (
	hexKeyPattern       = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	base64URLKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// ErrEncryptionKey reports a registry encryption key that is not 32 bytes
// written as hex or base64url. It carries no part of the value.
var ErrEncryptionKey = errors.New("SHUTTER_ENCRYPTION_KEY must be 32 bytes encoded as hex or base64url")

// Envelope failures. None of them names the Space, the scope, or the secret.
var (
	errCapabilityKeyLength = errors.New("a Capability Key must contain 32 bytes")
	errKeyEnvelope         = errors.New("the sealed Capability Key has an invalid envelope")
	errSecretEnvelope      = errors.New("the sealed secret has an invalid envelope")
	errAuthentication      = errors.New("the sealed secret failed authentication")
)

// DecodeEncryptionKey reads the registry encryption key as an operator
// supplies it: 64 hex digits, or 43 base64url characters.
func DecodeEncryptionKey(value string) ([]byte, error) {
	switch {
	case hexKeyPattern.MatchString(value):
		key, err := hex.DecodeString(value)
		if err != nil {
			return nil, ErrEncryptionKey
		}

		return key, nil
	case base64URLKeyPattern.MatchString(value):
		// Not strict: like Node, the stray bits of the last character are ignored.
		key, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil || len(key) != encryptionKeyBytes {
			return nil, ErrEncryptionKey
		}

		return key, nil
	default:
		return nil, ErrEncryptionKey
	}
}

// Sealed is a secret sealed with AES-256-GCM: the nonce and the
// ciphertext-plus-tag, both unpadded base64url. It is the envelope the Node
// Control writes, so either implementation opens what the other sealed.
type Sealed struct {
	Nonce      string
	Ciphertext string
}

// Sealer seals and opens the secrets the registry stores: Capability Keys and
// resolver credentials. The additional data binds an envelope to its Space and
// a scope label, so a ciphertext cannot be moved between rows.
type Sealer struct {
	aead   cipher.AEAD
	random io.Reader
}

// NewSealer builds a Sealer from the 32-byte registry encryption key. random
// supplies nonces.
func NewSealer(key []byte, random io.Reader) (*Sealer, error) {
	if len(key) != encryptionKeyBytes {
		return nil, ErrEncryptionKey
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrEncryptionKey
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrEncryptionKey
	}

	return &Sealer{aead: aead, random: random}, nil
}

// additionalData is the length-framed list ["v1", spaceID, scope].
func additionalData(spaceID string, scope string) []byte {
	framed := []byte{}
	for _, part := range []string{"v1", spaceID, scope} {
		framed = binary.BigEndian.AppendUint32(framed, uint32(len(part)))
		framed = append(framed, part...)
	}

	return framed
}

// decodeEnvelopePart reads base64url as leniently as Node's Buffer does for the
// spellings a database can hold: either alphabet, padded or not.
func decodeEnvelopePart(value string) ([]byte, bool) {
	normalized := strings.NewReplacer("+", "-", "/", "_").Replace(strings.TrimRight(value, "="))
	decoded, err := base64.RawURLEncoding.DecodeString(normalized)

	return decoded, err == nil
}

// Seal seals one 32-byte Capability Key under its Space and key identifier.
func (sealer *Sealer) Seal(spaceID string, keyID string, key []byte) (Sealed, error) {
	if len(key) != capabilityKeyBytes {
		return Sealed{}, errCapabilityKeyLength
	}

	return sealer.SealSecret(spaceID, keyID, key)
}

// Open opens a sealed Capability Key.
func (sealer *Sealer) Open(spaceID string, keyID string, sealed Sealed) ([]byte, error) {
	ciphertext, ok := decodeEnvelopePart(sealed.Ciphertext)
	if !ok || len(ciphertext) != capabilityKeyBytes+tagBytes {
		return nil, errKeyEnvelope
	}

	return sealer.OpenSecret(spaceID, keyID, sealed)
}

// SealSecret seals a secret of any length under the Space and a scope label.
func (sealer *Sealer) SealSecret(spaceID string, scope string, plaintext []byte) (Sealed, error) {
	nonce := make([]byte, nonceBytes)
	if _, err := io.ReadFull(sealer.random, nonce); err != nil {
		return Sealed{}, errors.New("no randomness for a nonce")
	}

	ciphertext := sealer.aead.Seal(nil, nonce, plaintext, additionalData(spaceID, scope))

	return Sealed{
		Nonce:      base64.RawURLEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawURLEncoding.EncodeToString(ciphertext),
	}, nil
}

// OpenSecret opens a secret sealed under the Space and scope label.
func (sealer *Sealer) OpenSecret(spaceID string, scope string, sealed Sealed) ([]byte, error) {
	nonce, nonceOK := decodeEnvelopePart(sealed.Nonce)
	ciphertext, ciphertextOK := decodeEnvelopePart(sealed.Ciphertext)
	if !nonceOK || !ciphertextOK || len(nonce) != nonceBytes || len(ciphertext) <= tagBytes {
		return nil, errSecretEnvelope
	}

	plaintext, err := sealer.aead.Open(nil, nonce, ciphertext, additionalData(spaceID, scope))
	if err != nil {
		return nil, errAuthentication
	}

	return plaintext, nil
}
