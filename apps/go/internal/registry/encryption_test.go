package registry

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
)

func TestSealerRoundTripsACapabilityKeyWithEitherMasterKeyEncoding(t *testing.T) {
	master := randomKey(t)
	for _, encoded := range []string{hex.EncodeToString(master), base64.RawURLEncoding.EncodeToString(master)} {
		decoded, err := DecodeEncryptionKey(encoded)
		if err != nil {
			t.Fatal(err)
		}
		sealer, err := NewSealer(decoded, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}

		key := randomKey(t)
		sealed, err := sealer.Seal("example-private", "key-1", key)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := sealer.Open("example-private", "key-1", sealed)
		if err != nil || !bytes.Equal(opened, key) {
			t.Fatalf("opened %x (%v), want %x", opened, err, key)
		}
	}
}

func TestSealerAuthenticatesTheSpaceAndKeyIdentifiers(t *testing.T) {
	sealer, err := NewSealer(randomKey(t), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := sealer.Seal("example-private", "key-1", randomKey(t))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := sealer.Open("another-space", "key-1", sealed); !errors.Is(err, errAuthentication) {
		t.Fatalf("another Space opened the key: %v", err)
	}
	if _, err := sealer.Open("example-private", "key-2", sealed); !errors.Is(err, errAuthentication) {
		t.Fatalf("another key identifier opened the key: %v", err)
	}
}

func TestSealerRefusesMalformedInput(t *testing.T) {
	if _, err := DecodeEncryptionKey("too-short"); !errors.Is(err, ErrEncryptionKey) {
		t.Fatalf("a malformed master key was accepted: %v", err)
	}
	if _, err := NewSealer(make([]byte, 16), rand.Reader); !errors.Is(err, ErrEncryptionKey) {
		t.Fatalf("a 16-byte master key was accepted: %v", err)
	}

	sealer, err := NewSealer(randomKey(t), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sealer.Seal("space", "key-1", make([]byte, 31)); err == nil {
		t.Fatal("a 31-byte Capability Key was sealed")
	}

	secret, err := sealer.SealSecret("space", "resolver:r:A", []byte("a longer secret than a key, well past thirty-two bytes"))
	if err != nil {
		t.Fatal(err)
	}
	// A sealed secret of another length is not a Capability Key envelope.
	if _, err := sealer.Open("space", "resolver:r:A", secret); !errors.Is(err, errKeyEnvelope) {
		t.Fatalf("a secret opened as a Capability Key: %v", err)
	}
	for _, broken := range []Sealed{
		{Nonce: "AAAA", Ciphertext: secret.Ciphertext},
		{Nonce: secret.Nonce, Ciphertext: "AAAA"},
		{Nonce: secret.Nonce, Ciphertext: "not base64url!"},
		{Nonce: "", Ciphertext: ""},
	} {
		if _, err := sealer.OpenSecret("space", "resolver:r:A", broken); !errors.Is(err, errSecretEnvelope) {
			t.Fatalf("envelope %+v: %v", broken, err)
		}
	}
}
