package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCollectPreservesFieldsAndAddsResetCountdown(t *testing.T) {
	now := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/claude":
			require.Equal(t, "Bearer claude-token", r.Header.Get("Authorization"))
			require.Equal(t, "oauth-2025-04-20", r.Header.Get("anthropic-beta"))
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":84,"resets_at":"2026-10-22T01:02:00.123+00:00","used_dollars":0,"locked_reason":null},"seven_day":null}`))
		case "/codex":
			require.Equal(t, "Bearer codex-token", r.Header.Get("Authorization"))
			require.Equal(t, "account", r.Header.Get("ChatGPT-Account-Id"))
			_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":604800,"reset_at":1792713720},"secondary_window":null}}`))
		}
	}))
	defer server.Close()
	c := client{http: server.Client(), claudeURL: server.URL + "/claude", codexURL: server.URL + "/codex"}
	report := c.collect(context.Background(), stored(login{token: "claude-token"}), stored(login{token: "codex-token", account: "account"}), now)
	require.NoError(t, report.err())
	require.JSONEq(t, `{"claude":{"five_hour":{"utilization":84,"resets_at":"Thu 22 Oct, 01:02","resets_in":"1h 2m","used_dollars":0,"locked_reason":null},"seven_day":null,"fetched_at":"2026-10-22T00:00:00Z","error":null},"codex":{"five_hour":null,"seven_day":{"used_percent":20,"resets_at":"Fri 23 Oct, 00:02","resets_in":"1d 2m"},"fetched_at":"2026-10-22T00:00:00Z","error":null}}`, mustJSON(t, report))
}

func TestCollectKeepsOtherProviderWhenOneIsRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/claude" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("sensitive-response"))
			return
		}
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":null}}}`))
	}))
	defer server.Close()
	c := client{http: server.Client(), claudeURL: server.URL + "/claude", codexURL: server.URL + "/codex"}
	report := c.collect(context.Background(), stored(login{source: "macOS Keychain"}), stored(login{source: "auth.json"}), time.Now())
	require.NoError(t, report.err())
	require.NotNil(t, report.Claude.Error)
	require.Contains(t, *report.Claude.Error, "401")
	require.Contains(t, *report.Claude.Error, "sign in again using the provider CLI (token read from macOS Keychain)")
	require.NotContains(t, *report.Claude.Error, "sensitive-response")
	require.Nil(t, report.Codex.Error)
	require.Equal(t, float64(20), report.Codex.FiveHour["used_percent"])
}

func TestCollectFailsOnlyWhenEveryProviderFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	c := client{http: server.Client(), claudeURL: server.URL, codexURL: server.URL}
	signedOut := login{err: fmt.Errorf("%w; run `codex login`", errSignedOut)}
	err := c.collect(context.Background(), stored(login{}), stored(signedOut), time.Now()).err()
	require.EqualError(t, err, "no usage to show\nClaude: usage API returned HTTP 429; rate limited; retry in 5m\nCodex: not signed in; run `codex login`")
}

func TestCollectReusesUsageForAMinute(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/claude" {
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":84,"resets_at":"2026-10-22T01:02:00Z"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"email":"private@example.com","rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":1792630920}}}`))
	}))
	defer server.Close()
	c := client{http: server.Client(), claudeURL: server.URL + "/claude", codexURL: server.URL + "/codex", cache: cache{dir: t.TempDir()}}
	now := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	c.collect(context.Background(), stored(login{}), stored(login{}), now)
	require.EqualValues(t, 2, requests.Load())

	unread := func() login { t.Error("credentials read despite a fresh cache"); return login{} }
	report := c.collect(context.Background(), unread, unread, now.Add(59*time.Second))
	require.EqualValues(t, 2, requests.Load())
	require.Equal(t, float64(84), report.Claude.FiveHour["utilization"])
	require.Equal(t, "1h 1m", report.Claude.FiveHour["resets_in"])
	require.Equal(t, float64(20), report.Codex.FiveHour["used_percent"])
	require.Equal(t, "1h 1m", report.Codex.FiveHour["resets_in"])

	c.collect(context.Background(), stored(login{}), stored(login{}), now.Add(time.Minute))
	require.EqualValues(t, 4, requests.Load())
	c.refresh = true
	c.collect(context.Background(), stored(login{}), stored(login{}), now.Add(61*time.Second))
	require.EqualValues(t, 6, requests.Load())

	entry, err := os.ReadFile(filepath.Join(c.cache.dir, "codex.json"))
	require.NoError(t, err)
	require.NotContains(t, string(entry), "private@example.com")
}

func TestCollectFallsBackToRecentUsage(t *testing.T) {
	now := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name   string
		status int
		token  string
		age    time.Duration
		shown  bool
	}{
		{"rate limited", http.StatusTooManyRequests, "token", 12 * time.Minute, true},
		{"server error", http.StatusBadGateway, "token", 12 * time.Minute, true},
		{"login rejected", http.StatusUnauthorized, "token", 12 * time.Minute, false},
		{"different login", http.StatusTooManyRequests, "other", 12 * time.Minute, false},
		{"too old", http.StatusTooManyRequests, "token", time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := http.StatusOK
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":84,"resets_at":"2026-10-22T01:02:00Z"}}`))
			}))
			defer server.Close()
			c := client{http: server.Client(), claudeURL: server.URL, codexURL: server.URL, cache: cache{dir: t.TempDir()}}
			signedOut := stored(login{err: errSignedOut})
			c.collect(context.Background(), stored(login{token: "token"}), signedOut, now)

			status = test.status
			report := c.collect(context.Background(), stored(login{token: test.token}), signedOut, now.Add(test.age))
			require.NotNil(t, report.Claude.Error)
			require.Contains(t, *report.Claude.Error, fmt.Sprint(test.status))
			if !test.shown {
				require.Nil(t, report.Claude.FiveHour)
				require.Error(t, report.err())
				return
			}
			require.NoError(t, report.err())
			require.Equal(t, "50m", report.Claude.FiveHour["resets_in"])
			text := render(report, false, 120, true)
			require.Contains(t, text, "84%")
			require.Contains(t, text, "from 12m ago")
		})
	}
}

func TestMissingCodexLoginCountsAsSignedOut(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	require.ErrorIs(t, loadCodex().err, errSignedOut)
}

func stored(auth login) func() login {
	return func() login { return auth }
}

func TestCountdownBoundaries(t *testing.T) {
	for _, test := range []struct {
		seconds int
		want    string
	}{
		{-1, "now"}, {0, "now"}, {1, "less than 1m"}, {59, "less than 1m"}, {60, "1m"}, {3600, "1h"}, {90061, "1d 1h 1m"},
	} {
		require.Equal(t, test.want, countdown(time.Duration(test.seconds)*time.Second))
	}
}
