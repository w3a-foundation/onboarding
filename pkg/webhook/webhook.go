// Package webhook delivers outbound state-change events to member-
// sponsor URLs registered via the /v1/onboarding/webhooks/state-change
// endpoint. Each delivery is HMAC-SHA256-signed with the per-
// subscription secret (header X-W3A-Signature) and carries an
// idempotency key (header X-W3A-Idempotency-Key) so members can
// dedupe replays.
//
// Delivery is best-effort with bounded retry: the Dispatcher attempts
// up to MaxAttempts deliveries with exponential backoff capped at
// MaxBackoff. Successes (2xx) drain the entry; failures are retried
// until exhaustion, after which the entry is logged and dropped (the
// audit log records the firing intent; the destination's failure is
// the destination's problem).
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Event is the JSON body sent to subscribers on each state change.
type Event struct {
	EventID        string    `json:"event_id"`
	ApplicationID  string    `json:"application_id"`
	SponsorRef     string    `json:"sponsor_member_ref,omitempty"`
	PrevState      string    `json:"prev_state,omitempty"`
	NextState      string    `json:"next_state"`
	Actor          string    `json:"actor,omitempty"`
	Rationale      string    `json:"rationale,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
}

// Delivery is one queued attempt to send an Event to a URL.
type Delivery struct {
	URL    string
	Secret string
	Event  Event
}

// Dispatcher delivers events to subscriber URLs with bounded retry.
// Construct one per service; Send is goroutine-safe.
type Dispatcher struct {
	http        *http.Client
	MaxAttempts int
	MaxBackoff  time.Duration
}

// New returns a Dispatcher with sensible defaults: HTTPClient timeout
// 10s, MaxAttempts 5, MaxBackoff 1m.
func New(client *http.Client) *Dispatcher {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Dispatcher{
		http:        client,
		MaxAttempts: 5,
		MaxBackoff:  time.Minute,
	}
}

// Send delivers one event synchronously, retrying on transient
// failure. Returns nil on a 2xx response within MaxAttempts, or the
// final attempt's error otherwise. Cancellation via ctx aborts retries.
func (d *Dispatcher) Send(ctx context.Context, del Delivery) error {
	if del.URL == "" {
		return errors.New("webhook: URL required")
	}
	body, err := json.Marshal(del.Event)
	if err != nil {
		return fmt.Errorf("webhook: marshal: %w", err)
	}
	sig := Sign(del.Secret, body)
	idempotency := del.Event.EventID
	if idempotency == "" {
		idempotency = newIdempotencyKey()
	}

	var lastErr error
	backoff := 500 * time.Millisecond
	for attempt := 1; attempt <= d.MaxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		err := d.attempt(ctx, del.URL, body, sig, idempotency)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == d.MaxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > d.MaxBackoff {
			backoff = d.MaxBackoff
		}
	}
	return fmt.Errorf("webhook: exhausted %d attempts: %w", d.MaxAttempts, lastErr)
}

func (d *Dispatcher) attempt(ctx context.Context, url string, body []byte, sig, idempotency string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-W3A-Signature", sig)
	req.Header.Set("X-W3A-Idempotency-Key", idempotency)
	req.Header.Set("User-Agent", "w3a-onboarding-webhook/1")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("webhook: status %d", resp.StatusCode)
}

// Sign returns the lowercase hex HMAC-SHA256 of body under secret,
// prefixed with "sha256=". Subscribers verify by recomputing the same
// HMAC over the raw body and constant-time comparing.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify is the subscriber-side helper: returns true iff the provided
// signature header matches the recomputed HMAC over body.
func Verify(secret string, body []byte, signature string) bool {
	want := Sign(secret, body)
	return hmac.Equal([]byte(want), []byte(signature))
}

func newIdempotencyKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UTC().Format(time.RFC3339Nano)
	}
	return hex.EncodeToString(b[:])
}
