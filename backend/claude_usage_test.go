package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// claudeTestTile points a claude tile at a fake usage endpoint and a temp credentials file.
func claudeTestTile(t *testing.T, id string, handler http.HandlerFunc) (TileConfig, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(creds, []byte(`{"claudeAiOauth":{"accessToken":"tok","subscriptionType":"max"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tile := TileConfig{ID: id, Type: "claude", Name: "Claude", envPrefix: tileEnvPrefix(id)}
	t.Setenv(tile.EnvKey("AUTH_FILE"), creds)
	t.Setenv(tile.EnvKey("URL"), srv.URL)
	return tile, &calls
}

const claudeUsageOK = `{"five_hour":{"utilization":12,"resets_at":"2026-10-20T05:00:00Z"},"seven_day":{"utilization":40}}`

func TestClaudeUsageCachedAndSingleFlight(t *testing.T) {
	tile, calls := claudeTestTile(t, "claude-cache-test", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		w.Write([]byte(claudeUsageOK))
	})
	var wg sync.WaitGroup
	results := make([]ProviderResult, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results[i] = fetchAnthropic(http.DefaultClient, tile) }(i)
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("parallel fetches made %d upstream calls, want 1", n)
	}
	for _, r := range results {
		if r.Status != "ok" || metricByLabel(r, "5 h") == nil {
			t.Fatalf("unexpected result %+v", r)
		}
	}
	fetchAnthropic(http.DefaultClient, tile)
	if n := calls.Load(); n != 1 {
		t.Fatalf("fresh cache still called upstream (%d calls)", n)
	}
	t.Setenv(tile.EnvKey("CACHE_SECONDS"), "0")
	fetchAnthropic(http.DefaultClient, tile)
	if n := calls.Load(); n != 2 {
		t.Fatalf("CACHE_SECONDS=0 should refetch, got %d calls", n)
	}
}

func TestClaudeUsageBacksOffAfter429(t *testing.T) {
	tile, calls := claudeTestTile(t, "claude-429-test", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	first := fetchAnthropic(http.DefaultClient, tile)
	second := fetchAnthropic(http.DefaultClient, tile)
	if n := calls.Load(); n != 1 {
		t.Fatalf("calls during backoff = %d, want 1", n)
	}
	for _, r := range []ProviderResult{first, second} {
		if r.Status != "error" || !strings.Contains(r.Message, "HTTP 429") || !strings.Contains(r.Message, "next try at") {
			t.Fatalf("unexpected result %+v", r)
		}
	}
	st := claudeUsageStateFor(tile.Get("AUTH_FILE"))
	if wait := time.Until(st.nextTry); wait < 119*time.Minute {
		t.Fatalf("Retry-After ignored: next try in %s", wait)
	}
}

func TestClaudeUsageBackoffGrowsAndCaps(t *testing.T) {
	st := &claudeUsageState{}
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		st.rateLimited(0)
		if st.backoff != w {
			t.Fatalf("429 #%d: backoff %s, want %s", i+1, st.backoff, w)
		}
	}
}

// An expired access token (401) is exchanged at the token endpoint and the
// rotated tokens are written back. The token endpoint rate-limits the
// "anthropic" and "claude-code/..." user agents, so the request must not use them.
func TestClaudeRefreshOn401(t *testing.T) {
	var tokenUA atomic.Value
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenUA.Store(r.Header.Get("User-Agent"))
		w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`))
	}))
	t.Cleanup(tokenSrv.Close)

	tile, calls := claudeTestTile(t, "claude-refresh-test", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(claudeUsageOK))
	})
	path := os.Getenv(tile.EnvKey("AUTH_FILE"))
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"old","refreshToken":"old-refresh","subscriptionType":"max"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tile.EnvKey("TOKEN_URL"), tokenSrv.URL)

	r := fetchAnthropic(http.DefaultClient, tile)
	if r.Status != "ok" || metricByLabel(r, "5 h") == nil {
		t.Fatalf("unexpected result %+v", r)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("usage calls = %d, want 2 (401, then retry with the new token)", n)
	}
	ua, _ := tokenUA.Load().(string)
	if ua != claudeTokenUserAgent || ua == "anthropic" || strings.HasPrefix(ua, "claude-code/") {
		t.Fatalf("token endpoint User-Agent = %q", ua)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "new-access") || !strings.Contains(string(saved), "new-refresh") {
		t.Fatalf("rotated tokens were not written back: %s", saved)
	}
}

// A token the credentials file marks as expired is refreshed before the usage
// endpoint is called, so the dead token is never sent there.
func TestClaudeRefreshesExpiredTokenBeforeUsage(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`))
	}))
	t.Cleanup(tokenSrv.Close)

	tile, calls := claudeTestTile(t, "claude-expired-test", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new-access" {
			t.Errorf("usage endpoint got %q", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(claudeUsageOK))
	})
	path := os.Getenv(tile.EnvKey("AUTH_FILE"))
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"old","refreshToken":"old-refresh","expiresAt":1000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tile.EnvKey("TOKEN_URL"), tokenSrv.URL)

	if r := fetchAnthropic(http.DefaultClient, tile); r.Status != "ok" {
		t.Fatalf("unexpected result %+v", r)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("usage calls = %d, want 1", n)
	}
}

// claudeExpiredTile is a claude tile whose credentials file marks the token as
// expired and whose token endpoint always fails.
func claudeExpiredTile(t *testing.T, id string, usage http.HandlerFunc) (TileConfig, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var tokenCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(tokenSrv.Close)
	tile, calls := claudeTestTile(t, id, usage)
	path := os.Getenv(tile.EnvKey("AUTH_FILE"))
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"old","refreshToken":"old-refresh","expiresAt":1000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tile.EnvKey("TOKEN_URL"), tokenSrv.URL)
	return tile, calls, &tokenCalls
}

// A failed proactive refresh does not skip the usage call: a token that still
// works despite a stale expiresAt keeps the tile alive.
func TestClaudeFailedProactiveRefreshStillTriesUsage(t *testing.T) {
	tile, calls, tokenCalls := claudeExpiredTile(t, "claude-stale-expiry-test", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(claudeUsageOK))
	})
	if r := fetchAnthropic(http.DefaultClient, tile); r.Status != "ok" {
		t.Fatalf("unexpected result %+v", r)
	}
	if calls.Load() != 1 || tokenCalls.Load() != 1 {
		t.Fatalf("usage calls = %d, token calls = %d, want 1 and 1", calls.Load(), tokenCalls.Load())
	}
}

// When the token really is dead, the 401 path reports the refresh failure and
// the cooldown keeps the token endpoint from being called a second time.
func TestClaudeFailedRefreshAndDeadTokenReportsError(t *testing.T) {
	tile, calls, tokenCalls := claudeExpiredTile(t, "claude-dead-token-test", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	r := fetchAnthropic(http.DefaultClient, tile)
	if r.Status != "error" || !strings.Contains(r.Message, "Token expired and refresh failed") {
		t.Fatalf("unexpected result %+v", r)
	}
	if calls.Load() != 1 || tokenCalls.Load() != 1 {
		t.Fatalf("usage calls = %d, token calls = %d, want 1 and 1", calls.Load(), tokenCalls.Load())
	}
}
