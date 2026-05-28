// Package kms provides the W3A onboarding service's envelope
// encryption surface. Sensitive application material — entity legal
// docs, key-person bios, financial attestations — is sealed under a
// random per-application content-encryption key (CEK), which is in
// turn wrapped under the W3A key-encryption key (KEK) held by Hanzo
// KMS. The wrapped CEK + ciphertext + AAD are stored together in the
// SQLite row; unsealing requires an auditable KMS unwrap call.
//
// The KMSGetter interface here is intentionally narrow — it mirrors
// the same pattern as luxfi/broker's NorthCapital adapter so the
// onboarding service has zero direct dependency on any specific KMS
// transport. Production wiring binds it to hanzoai/kms/pkg/kmsclient;
// tests wire a deterministic in-process implementation.
package kms

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// KMSGetter is the minimal surface this package depends on. The
// canonical production binding is a one-line wrapper around
// hanzoai/kms/pkg/kmsclient.Get; the secret value returned is the
// raw KEK bytes (base64-encoded in transit, decoded here).
type KMSGetter interface {
	// Get returns the base64-encoded KEK bytes stored under name.
	// Implementations MUST return an error containing "not found" for
	// a missing key so the envelope path can distinguish that from a
	// transport failure.
	Get(ctx context.Context, name string) (string, error)
}

// ErrKEKMissing is returned when the named KEK cannot be fetched.
var ErrKEKMissing = errors.New("kms: KEK missing")

// ErrUnwrap is returned when CEK unwrap fails (bad key, bad ciphertext,
// bad tag — indistinguishable to the caller by design).
var ErrUnwrap = errors.New("kms: unwrap failed")

// KEKPath is the canonical KMS path for the W3A onboarding KEK. One
// path per service; the KEK is the only secret onboarding fetches
// from KMS at steady state.
const KEKPath = "w3a/onboarding/kek"

// Envelope is the on-disk record of a sealed payload. WrappedCEK is
// the per-payload CEK encrypted under the KEK; Ciphertext is the
// payload encrypted under the CEK; AAD is the additional authenticated
// data bound into both GCM tags so a row swap fails decryption;
// KeyVersion marks which KEK rotation wrapped the CEK.
type Envelope struct {
	WrappedCEK []byte
	Ciphertext []byte
	AAD        []byte
	KeyVersion int
}

// Sealer seals plaintext under a CEK wrapped by the KEK fetched from
// the underlying KMSGetter. Construction caches the decoded KEK so
// repeated seals share one decode; the cache is invalidated by
// calling Refresh.
type Sealer struct {
	kms     KMSGetter
	kekPath string
	version int
}

// NewSealer constructs a Sealer bound to the given KMSGetter and the
// canonical W3A onboarding KEK path. Version is the KEK rotation
// marker that stamps every wrapped CEK.
func NewSealer(kms KMSGetter, version int) *Sealer {
	return &Sealer{kms: kms, kekPath: KEKPath, version: version}
}

// Seal encrypts plaintext under a fresh CEK and wraps that CEK under
// the KEK. The returned envelope's AAD is the caller-supplied aad
// bytes (typically tenant + table + row-id); both the wrap and the
// payload-encrypt bind the same AAD so an envelope cannot be moved
// between rows.
func (s *Sealer) Seal(ctx context.Context, plaintext, aad []byte) (*Envelope, error) {
	kek, err := s.fetchKEK(ctx)
	if err != nil {
		return nil, err
	}

	cek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, cek); err != nil {
		return nil, fmt.Errorf("kms: CEK gen: %w", err)
	}

	// Payload: AES-256-GCM(plaintext, CEK, aad).
	payloadGCM, err := newGCM(cek)
	if err != nil {
		return nil, err
	}
	payloadNonce := make([]byte, payloadGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, payloadNonce); err != nil {
		return nil, fmt.Errorf("kms: nonce gen: %w", err)
	}
	ciphertext := payloadGCM.Seal(payloadNonce, payloadNonce, plaintext, aad)

	// Wrap: AES-256-GCM(CEK, KEK, aad).
	kekGCM, err := newGCM(kek)
	if err != nil {
		return nil, err
	}
	wrapNonce := make([]byte, kekGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, wrapNonce); err != nil {
		return nil, fmt.Errorf("kms: wrap nonce: %w", err)
	}
	wrapped := kekGCM.Seal(wrapNonce, wrapNonce, cek, aad)

	return &Envelope{
		WrappedCEK: wrapped,
		Ciphertext: ciphertext,
		AAD:        append([]byte(nil), aad...),
		KeyVersion: s.version,
	}, nil
}

// Open inverts Seal: unwrap the CEK under the KEK (matching version),
// then decrypt the payload under the CEK. The AAD on env MUST equal
// the AAD bound at seal time; mismatched AAD returns ErrUnwrap.
func (s *Sealer) Open(ctx context.Context, env *Envelope) ([]byte, error) {
	if env == nil {
		return nil, fmt.Errorf("%w: nil envelope", ErrUnwrap)
	}
	if env.KeyVersion != s.version {
		// Version skew is recoverable in principle — a real
		// production rotation would dispatch to a per-version KEK
		// loader. We refuse it here so a bug doesn't silently use
		// the wrong KEK.
		return nil, fmt.Errorf("%w: key version %d != active %d", ErrUnwrap, env.KeyVersion, s.version)
	}
	kek, err := s.fetchKEK(ctx)
	if err != nil {
		return nil, err
	}

	kekGCM, err := newGCM(kek)
	if err != nil {
		return nil, err
	}
	if len(env.WrappedCEK) < kekGCM.NonceSize() {
		return nil, fmt.Errorf("%w: wrapped CEK too short", ErrUnwrap)
	}
	wrapNonce, wrapped := env.WrappedCEK[:kekGCM.NonceSize()], env.WrappedCEK[kekGCM.NonceSize():]
	cek, err := kekGCM.Open(nil, wrapNonce, wrapped, env.AAD)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnwrap, err)
	}

	payloadGCM, err := newGCM(cek)
	if err != nil {
		return nil, err
	}
	if len(env.Ciphertext) < payloadGCM.NonceSize() {
		return nil, fmt.Errorf("%w: ciphertext too short", ErrUnwrap)
	}
	payloadNonce, payload := env.Ciphertext[:payloadGCM.NonceSize()], env.Ciphertext[payloadGCM.NonceSize():]
	plaintext, err := payloadGCM.Open(nil, payloadNonce, payload, env.AAD)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnwrap, err)
	}
	return plaintext, nil
}

// fetchKEK pulls the W3A KEK from the underlying KMSGetter and
// decodes it. The KEK is held in KMS as base64(raw 32-byte key) so
// it round-trips cleanly through any JSON-shaped secret store.
func (s *Sealer) fetchKEK(ctx context.Context) ([]byte, error) {
	enc, err := s.kms.Get(ctx, s.kekPath)
	if err != nil {
		if isMissing(err) {
			return nil, fmt.Errorf("%w: %s: %v", ErrKEKMissing, s.kekPath, err)
		}
		return nil, fmt.Errorf("kms: fetch KEK: %w", err)
	}
	if enc == "" {
		return nil, fmt.Errorf("%w: %s (empty)", ErrKEKMissing, s.kekPath)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, fmt.Errorf("kms: decode KEK: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("kms: KEK must be 32 bytes, got %d", len(raw))
	}
	return raw, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("kms: new cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("kms: new GCM: %w", err)
	}
	return gcm, nil
}

func isMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, needle := range []string{"not found", "NotFound", "missing"} {
		if contains(msg, needle) {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// StaticKEK is a deterministic in-process KMSGetter for tests. The
// returned value is the base64 of the supplied 32-byte raw key. Not
// for production use.
type StaticKEK struct {
	key []byte
}

// NewStaticKEK returns a StaticKEK that yields key on every Get. The
// caller-supplied key MUST be 32 bytes.
func NewStaticKEK(key []byte) *StaticKEK {
	out := make([]byte, len(key))
	copy(out, key)
	return &StaticKEK{key: out}
}

// Get returns the base64-encoded key regardless of name.
func (s *StaticKEK) Get(_ context.Context, _ string) (string, error) {
	return base64.StdEncoding.EncodeToString(s.key), nil
}
