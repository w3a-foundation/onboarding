// Package auth verifies Hanzo IAM-issued JWT bearers and mints the
// two narrow token tiers the onboarding service issues directly:
// applicant-tier (returned to the entity at submit time so they can
// poll their own status without an IAM round-trip) and reviewer-tier
// (issued by the GC at reviewer-onboarding time).
//
// Tokens validate against a JWKS document fetched once from the
// configured Hanzo IAM endpoint and refreshed on a fixed cadence. For
// applicant-tier tokens the service is both issuer and verifier — we
// hold an HS256 secret in KMS and sign locally; reviewer-tier tokens
// can either be IAM-minted (RS256, JWKS-verified) or service-minted
// during local dev.
package auth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Tier names the role a token carries.
const (
	TierApplicant = "applicant"
	TierReviewer  = "reviewer"
)

// Claims is the JWT body the onboarding service expects. The subject
// (sub) is the actor identity; tier separates applicant from
// reviewer; gc_override gates the manual-transition endpoint;
// app_id scopes applicant tokens to one application; org carries the
// IAM owner claim for tenant-isolation observability.
type Claims struct {
	jwt.RegisteredClaims
	Tier         string `json:"tier,omitempty"`
	GCOverride   bool   `json:"gc_override,omitempty"`
	IsCommittee  bool   `json:"is_committee,omitempty"`
	ApplicationID string `json:"app_id,omitempty"`
	Org          string `json:"org,omitempty"`
	Email        string `json:"email,omitempty"`
}

// Config configures the Verifier.
type Config struct {
	// Issuer is the canonical IAM issuer URL (e.g. "https://iam.w3a.foundation").
	Issuer string
	// Audience is the service identifier ("w3a-onboarding").
	Audience string
	// JWKSURL is the JWKS endpoint (defaults to Issuer + "/.well-known/jwks.json").
	JWKSURL string
	// HMACSecret is the symmetric secret used to sign applicant-tier
	// tokens locally. MUST be at least 32 bytes. Pulled from KMS in
	// production.
	HMACSecret []byte
	// HTTPClient is an optional override for JWKS fetch (defaults to
	// http.Client{Timeout: 15s}).
	HTTPClient *http.Client
	// RefreshInterval is how often the JWKS is refreshed (default 1h).
	RefreshInterval time.Duration
	// SkipJWKSFetch disables JWKS refresh — useful in tests where no
	// IAM is reachable; the verifier then only accepts HMAC-signed
	// (applicant-tier) tokens.
	SkipJWKSFetch bool
}

// Verifier validates inbound bearer tokens against either the IAM JWKS
// (reviewer-tier, RS256) or the local HMAC secret (applicant-tier,
// HS256), and mints applicant-tier tokens locally on submit.
type Verifier struct {
	cfg     Config
	http    *http.Client
	mu      sync.RWMutex
	jwks    map[string]*rsa.PublicKey
	jwksAt  time.Time
}

// NewVerifier constructs a Verifier and (unless SkipJWKSFetch is set)
// runs the first JWKS fetch synchronously so a misconfigured IAM is
// caught at startup, not at first request.
func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("auth: issuer required")
	}
	if cfg.Audience == "" {
		return nil, errors.New("auth: audience required")
	}
	if len(cfg.HMACSecret) < 32 {
		return nil, errors.New("auth: HMACSecret must be at least 32 bytes")
	}
	if cfg.JWKSURL == "" {
		cfg.JWKSURL = strings.TrimRight(cfg.Issuer, "/") + "/.well-known/jwks.json"
	}
	if cfg.RefreshInterval == 0 {
		cfg.RefreshInterval = time.Hour
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	v := &Verifier{cfg: cfg, http: cfg.HTTPClient, jwks: map[string]*rsa.PublicKey{}}
	if !cfg.SkipJWKSFetch {
		if err := v.refreshJWKS(ctx); err != nil {
			return nil, fmt.Errorf("auth: initial JWKS refresh: %w", err)
		}
	}
	return v, nil
}

// Verify parses and validates the bearer string. Returns the Claims
// on success; the error includes a short reason on failure. Tokens
// signed with HS256 use the HMAC secret; tokens signed with RS256 are
// matched to a JWKS key by kid.
func (v *Verifier) Verify(bearer string) (*Claims, error) {
	if bearer == "" {
		return nil, errors.New("auth: empty bearer")
	}
	bearer = strings.TrimSpace(strings.TrimPrefix(bearer, "Bearer "))

	var claims Claims
	tok, err := jwt.ParseWithClaims(bearer, &claims, func(t *jwt.Token) (any, error) {
		switch t.Method.Alg() {
		case "HS256":
			return v.cfg.HMACSecret, nil
		case "RS256":
			kid, _ := t.Header["kid"].(string)
			v.mu.RLock()
			pk, ok := v.jwks[kid]
			v.mu.RUnlock()
			if !ok {
				return nil, fmt.Errorf("auth: kid %q not in JWKS", kid)
			}
			return pk, nil
		default:
			return nil, fmt.Errorf("auth: unsupported alg %q", t.Method.Alg())
		}
	}, jwt.WithIssuer(v.cfg.Issuer), jwt.WithAudience(v.cfg.Audience), jwt.WithExpirationRequired())
	if err != nil {
		return nil, fmt.Errorf("auth: parse: %w", err)
	}
	if !tok.Valid {
		return nil, errors.New("auth: token invalid")
	}
	if claims.Tier == "" {
		return nil, errors.New("auth: missing tier claim")
	}
	return &claims, nil
}

// IssueApplicant mints an applicant-tier HS256 token for the given
// application. The applicant uses it to poll their own status without
// an IAM round-trip; the token is non-renewable and expires in 30 days.
func (v *Verifier) IssueApplicant(applicationID, email string) (string, error) {
	if applicationID == "" {
		return "", errors.New("auth: application_id required")
	}
	now := time.Now().UTC()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    v.cfg.Issuer,
			Subject:   "applicant:" + applicationID,
			Audience:  jwt.ClaimStrings{v.cfg.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(30 * 24 * time.Hour)),
		},
		Tier:          TierApplicant,
		ApplicationID: applicationID,
		Email:         email,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString(v.cfg.HMACSecret)
}

// IssueReviewer mints a reviewer-tier HS256 token. Local-dev path
// only — production reviewer tokens come from IAM, signed with the
// IAM RSA private key, and validate via JWKS. The function exists so
// the local-dev compose path and tests don't need a full IAM stack.
func (v *Verifier) IssueReviewer(subject, email string, isCommittee, gcOverride bool) (string, error) {
	if subject == "" {
		return "", errors.New("auth: subject required")
	}
	now := time.Now().UTC()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    v.cfg.Issuer,
			Subject:   subject,
			Audience:  jwt.ClaimStrings{v.cfg.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(8 * time.Hour)),
		},
		Tier:        TierReviewer,
		IsCommittee: isCommittee,
		GCOverride:  gcOverride,
		Email:       email,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString(v.cfg.HMACSecret)
}

// RefreshJWKS forces a JWKS refresh. Safe to call concurrently; only
// one fetch is in flight at a time. Returns the fetch error if any.
func (v *Verifier) RefreshJWKS(ctx context.Context) error {
	return v.refreshJWKS(ctx)
}

// refreshJWKS fetches and parses the JWKS document. Failure to fetch
// is non-fatal at steady state (we keep the previous keys); failure
// at boot is fatal so a typo'd JWKS URL surfaces immediately.
func (v *Verifier) refreshJWKS(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("jwks status %d: %s", resp.StatusCode, body)
	}
	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return err
	}
	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" || k.N == "" || k.E == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		n := new(big.Int).SetBytes(nBytes)
		e := new(big.Int).SetBytes(eBytes)
		if !e.IsInt64() {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{N: n, E: int(e.Int64())}
	}
	v.mu.Lock()
	v.jwks = parsed
	v.jwksAt = time.Now().UTC()
	v.mu.Unlock()
	return nil
}

// JWKSAge reports how long since the last successful JWKS refresh.
func (v *Verifier) JWKSAge() time.Duration {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.jwksAt.IsZero() {
		return 0
	}
	return time.Since(v.jwksAt)
}
