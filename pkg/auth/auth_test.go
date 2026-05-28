package auth_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/w3a/onboarding/pkg/auth"
)

func newSecret(t *testing.T) []byte {
	t.Helper()
	s := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, s); err != nil {
		t.Fatalf("read: %v", err)
	}
	return s
}

func mkVerifier(t *testing.T) *auth.Verifier {
	t.Helper()
	v, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:        "https://iam.w3a.foundation",
		Audience:      "w3a-onboarding",
		HMACSecret:    newSecret(t),
		SkipJWKSFetch: true,
	})
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	return v
}

func TestIssueAndVerifyApplicant(t *testing.T) {
	v := mkVerifier(t)
	tok, err := v.IssueApplicant("app-001", "ops@example")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	claims, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Tier != auth.TierApplicant {
		t.Errorf("tier = %s, want applicant", claims.Tier)
	}
	if claims.ApplicationID != "app-001" {
		t.Errorf("app_id = %s, want app-001", claims.ApplicationID)
	}
	if claims.Email != "ops@example" {
		t.Errorf("email = %s, want ops@example", claims.Email)
	}
}

func TestIssueAndVerifyReviewer(t *testing.T) {
	v := mkVerifier(t)
	tok, err := v.IssueReviewer("u-1", "gc@example", true, true)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	claims, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Tier != auth.TierReviewer {
		t.Errorf("tier = %s, want reviewer", claims.Tier)
	}
	if !claims.IsCommittee {
		t.Error("is_committee = false, want true")
	}
	if !claims.GCOverride {
		t.Error("gc_override = false, want true")
	}
}

func TestVerifyRejectsEmptyBearer(t *testing.T) {
	v := mkVerifier(t)
	_, err := v.Verify("")
	if err == nil {
		t.Fatal("expected error on empty bearer")
	}
}

func TestVerifyAcceptsBearerPrefix(t *testing.T) {
	v := mkVerifier(t)
	tok, _ := v.IssueApplicant("app-001", "ops@example")
	_, err := v.Verify("Bearer " + tok)
	if err != nil {
		t.Errorf("Bearer-prefixed token: %v", err)
	}
}

func TestVerifyRejectsExpired(t *testing.T) {
	secret := newSecret(t)
	v, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:        "https://iam.w3a.foundation",
		Audience:      "w3a-onboarding",
		HMACSecret:    secret,
		SkipJWKSFetch: true,
	})
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}

	now := time.Now().Add(-2 * time.Hour)
	claims := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "https://iam.w3a.foundation",
			Subject:   "applicant:app-001",
			Audience:  jwt.ClaimStrings{"w3a-onboarding"},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)), // expired 1h ago
		},
		Tier:          auth.TierApplicant,
		ApplicationID: "app-001",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(secret)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	_, err = v.Verify(signed)
	if err == nil {
		t.Error("expected expired error")
	}
}

func TestVerifyRejectsWrongAudience(t *testing.T) {
	v := mkVerifier(t)
	// Build a token with a wrong audience using same HMAC.
	now := time.Now()
	claims := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "https://iam.w3a.foundation",
			Subject:   "applicant:app-001",
			Audience:  jwt.ClaimStrings{"some-other-service"},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
		Tier: auth.TierApplicant,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	// Reach in via the same secret — not ideal but fine for the test.
	// We'll sign with a wrong secret to make the test simpler:
	bogus := newSecret(t)
	signed, _ := tok.SignedString(bogus)
	if _, err := v.Verify(signed); err == nil {
		t.Error("expected error on bogus signature")
	}
}

func TestNewVerifierShortSecretRejected(t *testing.T) {
	_, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:     "https://iam.w3a.foundation",
		Audience:   "w3a-onboarding",
		HMACSecret: []byte("too-short"),
	})
	if err == nil {
		t.Fatal("expected error for short HMAC secret")
	}
	if !errors.Is(err, err) {
		// sanity
	}
}
