package webhook_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w3a/onboarding/pkg/webhook"
)

func TestSignVerifyRoundTrip(t *testing.T) {
	secret := "s3cr3t-value"
	body := []byte(`{"hello":"world"}`)
	sig := webhook.Sign(secret, body)
	if !webhook.Verify(secret, body, sig) {
		t.Error("verify failed for correct signature")
	}
	if webhook.Verify("wrong-secret", body, sig) {
		t.Error("verify accepted wrong secret")
	}
	if webhook.Verify(secret, []byte("tampered"), sig) {
		t.Error("verify accepted tampered body")
	}
}

func TestSendDeliversOn2xx(t *testing.T) {
	var received int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&received, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		if got := r.Header.Get("X-W3A-Signature"); got == "" {
			t.Errorf("missing X-W3A-Signature header")
		}
		if got := r.Header.Get("X-W3A-Idempotency-Key"); got == "" {
			t.Errorf("missing X-W3A-Idempotency-Key header")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := webhook.New(nil)
	err := d.Send(context.Background(), webhook.Delivery{
		URL:    srv.URL,
		Secret: "abc",
		Event: webhook.Event{
			EventID:       "evt-1",
			ApplicationID: "app-1",
			NextState:     "UNDER_REVIEW",
			OccurredAt:    time.Now().UTC(),
		},
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if got := atomic.LoadInt32(&received); got != 1 {
		t.Errorf("server saw %d, want 1", got)
	}
}

func TestSendRetriesAndGivesUp(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := &webhook.Dispatcher{}
	*d = *webhook.New(nil)
	d.MaxAttempts = 2
	d.MaxBackoff = 5 * time.Millisecond
	err := d.Send(context.Background(), webhook.Delivery{
		URL:    srv.URL,
		Secret: "abc",
		Event: webhook.Event{
			EventID:       "evt-2",
			ApplicationID: "app-2",
			NextState:     "REJECTED",
			OccurredAt:    time.Now().UTC(),
		},
	})
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Errorf("hits = %d, want 2", got)
	}
}

func TestSendCancellationStops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := webhook.New(nil)
	d.MaxAttempts = 10
	d.MaxBackoff = time.Hour // would block forever
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := d.Send(ctx, webhook.Delivery{
		URL: srv.URL,
		Event: webhook.Event{
			EventID:       "evt-3",
			ApplicationID: "app-3",
			NextState:     "ACTIVE",
			OccurredAt:    time.Now().UTC(),
		},
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
}
