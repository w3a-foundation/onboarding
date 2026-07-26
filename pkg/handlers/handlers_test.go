package handlers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zap-proto/zip"

	"github.com/w3a/onboarding/pkg/audit"
	"github.com/w3a/onboarding/pkg/auth"
	"github.com/w3a/onboarding/pkg/handlers"
	"github.com/w3a/onboarding/pkg/kms"
	"github.com/w3a/onboarding/pkg/store"
	"github.com/w3a/onboarding/pkg/types"
	"github.com/w3a/onboarding/pkg/webhook"
)

type fixture struct {
	app        *zip.App
	verifier   *auth.Verifier
	store      *store.MemoryStore
	submitKey  []byte
}

func makeFixture(t *testing.T) *fixture {
	t.Helper()

	hmacSecret := make([]byte, 32)
	if _, err := rand.Read(hmacSecret); err != nil {
		t.Fatalf("hmac rand: %v", err)
	}
	submitKey := make([]byte, 32)
	if _, err := rand.Read(submitKey); err != nil {
		t.Fatalf("submit rand: %v", err)
	}
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		t.Fatalf("kek rand: %v", err)
	}

	verifier, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:        "https://iam.w3a.foundation",
		Audience:      "w3a-onboarding",
		HMACSecret:    hmacSecret,
		SkipJWKSFetch: true,
	})
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}

	st := store.NewMemoryStore()
	a := zip.New(zip.Config{AppName: "test", DisableStartupMessage: true})
	err = handlers.Register(a, handlers.Deps{
		Store:      st,
		Auth:       verifier,
		Sealer:     kms.NewSealer(kms.NewStaticKEK(kek), 1),
		Audit:      audit.New(st),
		Webhook:    webhook.New(&http.Client{}),
		SubmitHMAC: submitKey,
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return &fixture{app: a, verifier: verifier, store: st, submitKey: submitKey}
}

// roundtrip executes a request against the ZIP app using fiber's
// httptest hook. Returns status code and body bytes.
func (f *fixture) roundtrip(t *testing.T, method, path string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(buf)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := f.app.Fiber().Test(req)
	if err != nil {
		t.Fatalf("fiber test: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestHealth(t *testing.T) {
	f := makeFixture(t)
	code, _ := f.roundtrip(t, http.MethodGet, "/v1/onboarding/health", nil, nil)
	if code != 200 {
		t.Errorf("health = %d, want 200", code)
	}
}

func TestSubmitHappyPath(t *testing.T) {
	f := makeFixture(t)

	material := []byte("legal-docs:bytes")
	sig := handlers.SubmitHMACSignature(f.submitKey,
		"Atmen Ltd.", "UK", types.CategoryRegulatedFinancialEntity,
		"ops@atmen.example", "W3A-MBR-002", material)

	code, body := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Atmen Ltd.",
		"jurisdiction":          "UK",
		"contribution_category": "RegulatedFinancialEntity",
		"contact_email":         "ops@atmen.example",
		"sponsor_member_ref":    "W3A-MBR-002",
		"summary":               "UK consumer banking app",
		"material":              material,
		"signature":             sig,
	}, nil)

	if code != 201 {
		t.Fatalf("submit = %d, body=%s", code, body)
	}
	var resp struct {
		ApplicationID  string `json:"application_id"`
		State          string `json:"state"`
		ApplicantToken string `json:"applicant_token"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, body)
	}
	if resp.ApplicationID == "" || resp.ApplicantToken == "" || resp.State != "SUBMITTED" {
		t.Errorf("unexpected response: %+v", resp)
	}

	// Applicant should be able to GET their own status with the
	// returned token.
	code, body = f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications/"+resp.ApplicationID, nil, map[string]string{
		"Authorization": "Bearer " + resp.ApplicantToken,
	})
	if code != 200 {
		t.Fatalf("get own = %d, body=%s", code, body)
	}
	var dto map[string]any
	_ = json.Unmarshal(body, &dto)
	if dto["state"] != "SUBMITTED" {
		t.Errorf("dto state = %v, want SUBMITTED", dto["state"])
	}
	if dto["material_present"] != true {
		t.Errorf("dto material_present = %v, want true", dto["material_present"])
	}
	// Sealed material MUST NOT bleed through.
	for _, k := range []string{"material", "material_ciphertext"} {
		if _, ok := dto[k]; ok {
			t.Errorf("DTO leaked %q", k)
		}
	}
}

func TestSubmitRejectsBadHMAC(t *testing.T) {
	f := makeFixture(t)
	code, _ := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Foo",
		"jurisdiction":          "US",
		"contribution_category": "Infrastructure",
		"contact_email":         "x@y",
		"material":              []byte("m"),
		"signature":             "deadbeef",
	}, nil)
	if code != 401 {
		t.Errorf("bad signature = %d, want 401", code)
	}
}

func TestSubmitRejectsBadCategory(t *testing.T) {
	f := makeFixture(t)
	mat := []byte("m")
	sig := handlers.SubmitHMACSignature(f.submitKey, "Foo", "US",
		types.ContributionCategory("NotARealCategory"), "x@y", "", mat)
	code, body := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Foo",
		"jurisdiction":          "US",
		"contribution_category": "NotARealCategory",
		"contact_email":         "x@y",
		"material":              mat,
		"signature":             sig,
	}, nil)
	if code != 400 {
		t.Errorf("bad category = %d body=%s, want 400", code, body)
	}
}

func TestApplicantCannotReadOtherApplication(t *testing.T) {
	f := makeFixture(t)

	// Submit one.
	mat := []byte("m")
	sig := handlers.SubmitHMACSignature(f.submitKey, "Foo", "US",
		types.CategoryInfrastructure, "x@y", "", mat)
	_, body := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Foo",
		"jurisdiction":          "US",
		"contribution_category": "Infrastructure",
		"contact_email":         "x@y",
		"material":              mat,
		"signature":             sig,
	}, nil)
	var first struct {
		ApplicationID  string `json:"application_id"`
		ApplicantToken string `json:"applicant_token"`
	}
	_ = json.Unmarshal(body, &first)

	// Try to GET a different (non-existent) id with first's token.
	code, _ := f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications/some-other-id", nil, map[string]string{
		"Authorization": "Bearer " + first.ApplicantToken,
	})
	if code != 403 {
		t.Errorf("cross-app read = %d, want 403", code)
	}
}

func TestReviewerLifecycle(t *testing.T) {
	f := makeFixture(t)
	mat := []byte("m")
	sig := handlers.SubmitHMACSignature(f.submitKey, "Foo", "US",
		types.CategoryInfrastructure, "x@y", "W3A-MBR-001", mat)
	_, body := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Foo",
		"jurisdiction":          "US",
		"contribution_category": "Infrastructure",
		"contact_email":         "x@y",
		"sponsor_member_ref":    "W3A-MBR-001",
		"material":              mat,
		"signature":             sig,
	}, nil)
	var first struct {
		ApplicationID string `json:"application_id"`
	}
	_ = json.Unmarshal(body, &first)

	// Two distinct reviewers.
	tokR1, _ := f.verifier.IssueReviewer("rev-1", "r1@example", true, false)
	tokR2, _ := f.verifier.IssueReviewer("rev-2", "r2@example", true, false)
	tokR3, _ := f.verifier.IssueReviewer("rev-3", "r3@example", true, true)

	code, body := f.roundtrip(t, http.MethodPost,
		"/v1/onboarding/applications/"+first.ApplicationID+"/review",
		map[string]any{"recommendation": "approve", "rationale": "ok"},
		map[string]string{"Authorization": "Bearer " + tokR1})
	if code != 201 {
		t.Fatalf("review 1 = %d body=%s", code, body)
	}

	code, body = f.roundtrip(t, http.MethodPost,
		"/v1/onboarding/applications/"+first.ApplicationID+"/review",
		map[string]any{"recommendation": "approve", "rationale": "ok"},
		map[string]string{"Authorization": "Bearer " + tokR2})
	if code != 201 {
		t.Fatalf("review 2 = %d body=%s", code, body)
	}

	// After two reviews we should be in COMMITTEE_VOTING.
	code, body = f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications/"+first.ApplicationID,
		nil, map[string]string{"Authorization": "Bearer " + tokR1})
	if code != 200 {
		t.Fatalf("get after reviews = %d body=%s", code, body)
	}
	var dto map[string]any
	_ = json.Unmarshal(body, &dto)
	if dto["state"] != "COMMITTEE_VOTING" {
		t.Errorf("state after 2 reviews = %v, want COMMITTEE_VOTING", dto["state"])
	}

	// Three approve votes → APPROVED → ONBOARDING.
	for _, tok := range []string{tokR1, tokR2, tokR3} {
		code, body = f.roundtrip(t, http.MethodPost,
			"/v1/onboarding/applications/"+first.ApplicationID+"/vote",
			map[string]any{"choice": "approve", "rationale": "yes"},
			map[string]string{"Authorization": "Bearer " + tok})
		if code != 201 {
			t.Fatalf("vote = %d body=%s", code, body)
		}
	}

	code, body = f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications/"+first.ApplicationID,
		nil, map[string]string{"Authorization": "Bearer " + tokR1})
	_ = json.Unmarshal(body, &dto)
	if dto["state"] != "ONBOARDING" {
		t.Errorf("state after vote quorum = %v, want ONBOARDING", dto["state"])
	}

	// Manual transition to ACTIVE (requires GCOverride).
	code, body = f.roundtrip(t, http.MethodPost,
		"/v1/onboarding/applications/"+first.ApplicationID+"/transition",
		map[string]any{"next": "ACTIVE", "rationale": "onboarding.complete"},
		map[string]string{"Authorization": "Bearer " + tokR3})
	if code != 200 {
		t.Fatalf("manual transition = %d body=%s", code, body)
	}
	_ = json.Unmarshal(body, &dto)
	if dto["state"] != "ACTIVE" {
		t.Errorf("state after activation = %v, want ACTIVE", dto["state"])
	}

	// Audit log should be readable by the reviewer.
	code, body = f.roundtrip(t, http.MethodGet,
		"/v1/onboarding/applications/"+first.ApplicationID+"/audit-log",
		nil, map[string]string{"Authorization": "Bearer " + tokR1})
	if code != 200 {
		t.Fatalf("audit log = %d body=%s", code, body)
	}
	var auditResp struct {
		Items []map[string]any `json:"items"`
		Count int              `json:"count"`
	}
	_ = json.Unmarshal(body, &auditResp)
	if auditResp.Count < 6 {
		t.Errorf("audit count = %d, want >=6 (submit + 2 reviews + 2 auto-transitions + 3 votes + approve + onboard + activate)", auditResp.Count)
	}
}

func TestListRequiresReviewer(t *testing.T) {
	f := makeFixture(t)
	code, _ := f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications", nil, nil)
	if code != 401 {
		t.Errorf("unauthenticated list = %d, want 401", code)
	}

	tokApp, _ := f.verifier.IssueApplicant("any-app", "x@y")
	code, _ = f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications", nil,
		map[string]string{"Authorization": "Bearer " + tokApp})
	if code != 403 {
		t.Errorf("applicant list = %d, want 403", code)
	}

	tokRev, _ := f.verifier.IssueReviewer("rev-1", "r1@y", true, false)
	code, _ = f.roundtrip(t, http.MethodGet, "/v1/onboarding/applications", nil,
		map[string]string{"Authorization": "Bearer " + tokRev})
	if code != 200 {
		t.Errorf("reviewer list = %d, want 200", code)
	}
}

func TestWithdrawIsApplicantOnly(t *testing.T) {
	f := makeFixture(t)
	mat := []byte("m")
	sig := handlers.SubmitHMACSignature(f.submitKey, "Foo", "US",
		types.CategoryInfrastructure, "x@y", "", mat)
	_, body := f.roundtrip(t, http.MethodPost, "/v1/onboarding/applications", map[string]any{
		"entity_name":           "Foo",
		"jurisdiction":          "US",
		"contribution_category": "Infrastructure",
		"contact_email":         "x@y",
		"material":              mat,
		"signature":             sig,
	}, nil)
	var first struct {
		ApplicationID  string `json:"application_id"`
		ApplicantToken string `json:"applicant_token"`
	}
	_ = json.Unmarshal(body, &first)

	// Reviewer attempting to withdraw should be 403.
	tokRev, _ := f.verifier.IssueReviewer("rev-1", "r1@y", true, true)
	code, _ := f.roundtrip(t, http.MethodPost,
		"/v1/onboarding/applications/"+first.ApplicationID+"/withdraw", nil,
		map[string]string{"Authorization": "Bearer " + tokRev})
	if code != 403 {
		t.Errorf("reviewer withdraw = %d, want 403", code)
	}

	// Applicant should succeed.
	code, body = f.roundtrip(t, http.MethodPost,
		"/v1/onboarding/applications/"+first.ApplicationID+"/withdraw", nil,
		map[string]string{"Authorization": "Bearer " + first.ApplicantToken})
	if code != 200 {
		t.Fatalf("applicant withdraw = %d body=%s", code, body)
	}
}
