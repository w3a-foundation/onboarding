package kms_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"

	"github.com/w3a/onboarding/pkg/kms"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, k); err != nil {
		t.Fatalf("read key: %v", err)
	}
	return k
}

func TestSealOpenRoundTrip(t *testing.T) {
	kek := newKey(t)
	sealer := kms.NewSealer(kms.NewStaticKEK(kek), 1)
	plaintext := []byte("financial-attestation:net-position=$120M")
	aad := []byte("app:abc123|table:applications|field:material")

	env, err := sealer.Seal(context.Background(), plaintext, aad)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if env.KeyVersion != 1 {
		t.Errorf("KeyVersion = %d, want 1", env.KeyVersion)
	}
	if len(env.Ciphertext) == 0 || len(env.WrappedCEK) == 0 {
		t.Fatal("seal produced empty ciphertext or wrappedCEK")
	}

	got, err := sealer.Open(context.Background(), env)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(got) != string(plaintext) {
		t.Errorf("open = %q, want %q", got, plaintext)
	}
}

func TestOpenRejectsAADMismatch(t *testing.T) {
	kek := newKey(t)
	sealer := kms.NewSealer(kms.NewStaticKEK(kek), 1)
	env, err := sealer.Seal(context.Background(), []byte("payload"), []byte("aad-a"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	env.AAD = []byte("aad-b") // tamper
	_, err = sealer.Open(context.Background(), env)
	if !errors.Is(err, kms.ErrUnwrap) {
		t.Errorf("expected ErrUnwrap on AAD mismatch, got %v", err)
	}
}

func TestOpenRejectsCiphertextTamper(t *testing.T) {
	kek := newKey(t)
	sealer := kms.NewSealer(kms.NewStaticKEK(kek), 1)
	env, err := sealer.Seal(context.Background(), []byte("payload"), []byte("aad"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	// Flip last byte of payload tag.
	env.Ciphertext[len(env.Ciphertext)-1] ^= 0x01
	_, err = sealer.Open(context.Background(), env)
	if !errors.Is(err, kms.ErrUnwrap) {
		t.Errorf("expected ErrUnwrap on tamper, got %v", err)
	}
}

func TestOpenRejectsWrongKEK(t *testing.T) {
	kek1 := newKey(t)
	kek2 := newKey(t)
	sealer1 := kms.NewSealer(kms.NewStaticKEK(kek1), 1)
	sealer2 := kms.NewSealer(kms.NewStaticKEK(kek2), 1)

	env, err := sealer1.Seal(context.Background(), []byte("payload"), []byte("aad"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	_, err = sealer2.Open(context.Background(), env)
	if !errors.Is(err, kms.ErrUnwrap) {
		t.Errorf("expected ErrUnwrap on wrong KEK, got %v", err)
	}
}

func TestOpenRejectsVersionSkew(t *testing.T) {
	kek := newKey(t)
	sealer := kms.NewSealer(kms.NewStaticKEK(kek), 1)
	env, err := sealer.Seal(context.Background(), []byte("payload"), []byte("aad"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	env.KeyVersion = 2 // skew
	_, err = sealer.Open(context.Background(), env)
	if !errors.Is(err, kms.ErrUnwrap) {
		t.Errorf("expected ErrUnwrap on version skew, got %v", err)
	}
}

// missingKEK is a KMSGetter that always returns a not-found-shaped error.
type missingKEK struct{}

func (missingKEK) Get(_ context.Context, _ string) (string, error) {
	return "", errors.New("secret not found")
}

func TestSealReportsMissingKEK(t *testing.T) {
	sealer := kms.NewSealer(missingKEK{}, 1)
	_, err := sealer.Seal(context.Background(), []byte("p"), []byte("a"))
	if !errors.Is(err, kms.ErrKEKMissing) {
		t.Errorf("expected ErrKEKMissing, got %v", err)
	}
}
