package tinvest

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallRetriesThenFails(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok", "test", 2, time.Millisecond, nil, "", false) // 2 retries => 3 attempts
	if err != nil {
		t.Fatal(err)
	}
	err = c.call(context.Background(), "UsersService", "GetAccounts", struct{}{}, &getAccountsResponse{})
	if err == nil {
		t.Fatal("expected error after exhausting attempts")
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestCallSendsBearerTokenInHeaderOnly(t *testing.T) {
	const token = "super-secret-token"
	var sawHeader, sawInBody bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeader = r.Header.Get("Authorization") == "Bearer "+token
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		sawInBody = strings.Contains(string(buf), token)
		w.Write([]byte(`{"accounts":[]}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, token, "test", 0, time.Millisecond, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Accounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sawHeader {
		t.Error("token was not sent in the Authorization header")
	}
	if sawInBody {
		t.Error("token leaked into the request body")
	}
}

func TestCallSucceedsAfterTransientError(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"accounts":[]}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok", "test", 3, time.Millisecond, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Accounts(context.Background()); err != nil {
		t.Fatalf("expected success on retry, got %v", err)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Errorf("attempts = %d, want 2", atomic.LoadInt32(&hits))
	}
}

func TestNewPrefersCAFileOverInsecureSkipVerify(t *testing.T) {
	caFile := writeTestCAPEM(t)
	client, err := New("https://example.test", "tok", "test", 0, time.Millisecond, nil, caFile, true)
	if err != nil {
		t.Fatal(err)
	}

	transport, ok := client.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.http.Transport)
	}
	if transport.TLSClientConfig.RootCAs == nil {
		t.Fatal("RootCAs is nil for configured TLS CA file")
	}
	if transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify is enabled despite configured TLS CA file")
	}
}

func writeTestCAPEM(t *testing.T) string {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(path, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLookupCacheWaiterSeesLeaderFailure: a transient leader failure is not
// memoized, so the waiter must still receive the leader's result instead of an
// empty entry that reads as success.
func TestLookupCacheWaiterSeesLeaderFailure(t *testing.T) {
	var hits int32
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			close(started)
			// The leader stays in flight long enough for the waiter to register
			// on the same key.
			time.Sleep(200 * time.Millisecond)
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"instrument":{"ticker":"GLRX"}}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok", "test", 0, time.Millisecond, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.InstrumentRef(ctx, "uid", "figi")
		leaderErr <- err
	}()
	<-started
	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.InstrumentRef(ctx, "uid", "figi")
		waiterErr <- err
	}()
	le, we := <-leaderErr, <-waiterErr
	if le == nil {
		t.Fatal("leader should report the transient failure")
	}
	if we == nil {
		t.Fatal("waiter must see the leader's failure, not a nil result")
	}
	if hits := atomic.LoadInt32(&hits); hits != 1 {
		t.Errorf("requests = %d, want a single coalesced request", hits)
	}
}

// TestCallDecodesResponseLargerThanLegacyLimit pins the December 2026 bug:
// the ~4.6 MB bond directory response exceeded the old 4 MiB read limit and
// was silently truncated into invalid JSON, so bonds never loaded while the
// smaller directories kept working.
func TestCallDecodesResponseLargerThanLegacyLimit(t *testing.T) {
	const legacyLimit = 4 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"instruments":[{"figi":"BBG00","ticker":"TEST"}],"pad":"` + strings.Repeat("x", legacyLimit) + `"}`
		w.Write([]byte(body))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok", "test", 0, time.Millisecond, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var resp instrumentsResponse
	if err := c.call(context.Background(), "InstrumentsService", "Bonds", map[string]string{}, &resp); err != nil {
		t.Fatalf("call with a %d-byte response: %v", legacyLimit+60, err)
	}
	if len(resp.Instruments) != 1 || resp.Instruments[0].Ticker != "TEST" {
		t.Errorf("instruments = %+v, want one TEST instrument", resp.Instruments)
	}
}
