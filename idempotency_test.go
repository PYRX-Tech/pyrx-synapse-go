package synapse

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// recordedRequest is one request seen by the test server.
type recordedRequest struct {
	Path string
	Body map[string]interface{}
}

// newRecordingClient starts a server that records every request and answers
// with the given statuses in order (the last one repeats). Status 200 returns a
// send response; any other status returns errBody (or a generic detail).
func newRecordingClient(t *testing.T, maxRetries int, statuses []int, errBody map[string]interface{}) (*Client, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []recordedRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		idx := len(seen)
		seen = append(seen, recordedRequest{Path: r.URL.Path, Body: body})
		mu.Unlock()

		status := statuses[len(statuses)-1]
		if idx < len(statuses) {
			status = statuses[idx]
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == 200 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"email_log_id": "el_1", "status": "queued"})
			return
		}
		payload := errBody
		if payload == nil {
			payload = map[string]interface{}{"detail": "boom"}
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(Config{
		APIKey:      testAPIKey,
		WorkspaceID: testWorkspaceID,
		BaseURL:     server.URL,
		Timeout:     5 * time.Second,
		MaxRetries:  maxRetries,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.sleepFunc = func(d time.Duration) {}

	return client, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), seen...)
	}
}

func sendParams() SendParams {
	return SendParams{
		TemplateSlug: "welcome",
		To:           map[string]interface{}{"email": "a@b.com"},
	}
}

func TestNewIdempotencyKey_IsUUIDv4(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		k, err := newIdempotencyKey()
		if err != nil {
			t.Fatalf("newIdempotencyKey: %v", err)
		}
		if !uuidV4Re.MatchString(k) {
			t.Fatalf("not a UUID v4: %q", k)
		}
		if seen[k] {
			t.Fatalf("duplicate key %q", k)
		}
		seen[k] = true
	}
}

// E5: empty key, 503 then 200 -> both attempts carry the same UUID v4 key.
func TestSend_GeneratesKeyAndReusesItOnRetry(t *testing.T) {
	client, requests := newRecordingClient(t, 3, []int{503, 200}, nil)

	resp, err := client.Send(sendParams())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if resp.EmailLogID != "el_1" {
		t.Errorf("expected el_1, got %q", resp.EmailLogID)
	}

	reqs := requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	for _, r := range reqs {
		if r.Path != "/v1/send" {
			t.Errorf("unexpected path %s", r.Path)
		}
	}
	k1, _ := reqs[0].Body["idempotency_key"].(string)
	k2, _ := reqs[1].Body["idempotency_key"].(string)
	if !uuidV4Re.MatchString(k1) {
		t.Fatalf("first attempt key is not a UUID v4: %q", k1)
	}
	if k1 != k2 {
		t.Errorf("key changed between attempts: %q vs %q", k1, k2)
	}
}

func TestSend_CallerKeyReusedUnchangedAcrossRetries(t *testing.T) {
	client, requests := newRecordingClient(t, 3, []int{500, 502, 200}, nil)

	p := sendParams()
	p.IdempotencyKey = "k1"
	if _, err := client.Send(p); err != nil {
		t.Fatalf("Send: %v", err)
	}

	reqs := requests()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	for i, r := range reqs {
		if r.Body["idempotency_key"] != "k1" {
			t.Errorf("attempt %d: expected k1, got %v", i, r.Body["idempotency_key"])
		}
	}
}

func TestSend_SeparateCallsGetDifferentKeys(t *testing.T) {
	client, requests := newRecordingClient(t, 1, []int{200}, nil)

	for i := 0; i < 2; i++ {
		if _, err := client.Send(sendParams()); err != nil {
			t.Fatalf("Send #%d: %v", i, err)
		}
	}

	reqs := requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	a, _ := reqs[0].Body["idempotency_key"].(string)
	b, _ := reqs[1].Body["idempotency_key"].(string)
	if !uuidV4Re.MatchString(a) || !uuidV4Re.MatchString(b) {
		t.Fatalf("keys must be UUID v4: %q %q", a, b)
	}
	if a == b {
		t.Errorf("two Send calls shared key %q", a)
	}
}

func TestSend_DoesNotMutateCallerParams(t *testing.T) {
	client, _ := newRecordingClient(t, 1, []int{200}, nil)

	p := sendParams()
	if _, err := client.Send(p); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if p.IdempotencyKey != "" {
		t.Errorf("caller params mutated: IdempotencyKey = %q", p.IdempotencyKey)
	}
}

func TestSend_ConflictAndReuseAreNotRetried(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
	}{
		{"409 in progress", 409, "idempotency_in_progress"},
		{"422 key reused", 422, "idempotency_key_reused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingClient(t, 3, []int{tc.status, 200},
				map[string]interface{}{"detail": "nope", "code": tc.code})

			_, err := client.Send(sendParams())
			if err == nil {
				t.Fatal("expected an error")
			}
			if n := len(requests()); n != 1 {
				t.Errorf("expected exactly 1 request (no retry), got %d", n)
			}

			var status int
			var code string
			var valErr *SynapseValidationError
			var apiErr *SynapseError
			switch {
			case errors.As(err, &valErr):
				status, code = valErr.Status, valErr.Code
			case errors.As(err, &apiErr):
				status, code = apiErr.Status, apiErr.Code
			default:
				t.Fatalf("unexpected error type %T", err)
			}
			if status != tc.status || code != tc.code {
				t.Errorf("expected %d/%s, got %d/%s", tc.status, tc.code, status, code)
			}
		})
	}
}

func TestOtherMethods_DoNotGetGeneratedKey(t *testing.T) {
	client, requests := newRecordingClient(t, 1, []int{200}, nil)

	_, _ = client.Track(TrackParams{ExternalID: "u1", EventName: "click"})
	_, _ = client.TrackBatch(TrackBatchParams{Events: []TrackParams{{ExternalID: "u1", EventName: "click"}}})
	_, _ = client.Identify(IdentifyParams{ExternalID: "u1"})
	_, _ = client.IdentifyBatch(IdentifyBatchParams{Contacts: []IdentifyParams{{ExternalID: "u1"}}})

	reqs := requests()
	if len(reqs) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(reqs))
	}
	for _, r := range reqs {
		if _, ok := r.Body["idempotency_key"]; ok {
			t.Errorf("%s body unexpectedly has idempotency_key", r.Path)
		}
	}
	events, _ := reqs[1].Body["events"].([]interface{})
	for _, e := range events {
		if m, ok := e.(map[string]interface{}); ok {
			if _, has := m["idempotency_key"]; has {
				t.Error("batch event gained idempotency_key")
			}
		}
	}
}
