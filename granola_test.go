package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// testGranolaClient points a client at a test server and disables the HTTP-client's own
// retries/throttle so the note-level retry can be tested in isolation.
func testGranolaClient(url string) *granolaClient {
	g := newGranolaClient("test-key")
	g.baseURL = url
	g.http.maxRetries = 0
	g.http.minInterval = 0
	return g
}

func withFastNoteRetries(t *testing.T, attempts int) {
	t.Helper()
	oldA, oldD := granolaNoteRetryAttempts, granolaNoteRetryDelay
	granolaNoteRetryAttempts = attempts
	granolaNoteRetryDelay = time.Millisecond
	t.Cleanup(func() {
		granolaNoteRetryAttempts = oldA
		granolaNoteRetryDelay = oldD
	})
}

func TestGetNoteRetriesOn5xx(t *testing.T) {
	withFastNoteRetries(t, 5)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) < 3 {
			http.Error(w, `{"error":"upstream"}`, http.StatusServiceUnavailable) // 503
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"not_x","object":"note","title":"Recovered"}`))
	}))
	defer srv.Close()

	note, raw, err := testGranolaClient(srv.URL).getNote("not_x")
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if note.ID != "not_x" || len(raw) == 0 {
		t.Errorf("unexpected note/raw: %+v", note)
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Errorf("expected 3 attempts (2 failures + 1 success), got %d", got)
	}
}

func TestGetNoteGivesUpOn5xx(t *testing.T) {
	withFastNoteRetries(t, 2) // 1 initial + 2 retries = 3 attempts
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "boom", http.StatusInternalServerError) // 500
	}))
	defer srv.Close()

	_, _, err := testGranolaClient(srv.URL).getNote("not_x")
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Errorf("expected 3 attempts (1 + 2 retries), got %d", got)
	}
}

func TestGetNoteNoRetryOn4xx(t *testing.T) {
	withFastNoteRetries(t, 5)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "not found", http.StatusNotFound) // 404
	}))
	defer srv.Close()

	if _, _, err := testGranolaClient(srv.URL).getNote("not_x"); err == nil {
		t.Fatal("expected error for 404")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("4xx must not be retried, expected 1 attempt, got %d", got)
	}
}
