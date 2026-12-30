package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type codexWindow struct {
	UsedPercent *float64 `json:"used_percent"`
	Seconds     int64    `json:"limit_window_seconds"`
	ResetAt     *int64   `json:"reset_at"`
}

type client struct {
	http      *http.Client
	claudeURL string
	codexURL  string
	cache     cache
	refresh   bool // fetch even when the cache is fresh
}

func newClient(refresh bool) client {
	return client{
		http:      &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		claudeURL: "https://api.anthropic.com/api/oauth/usage",
		codexURL:  "https://chatgpt.com/backend-api/wham/usage",
		cache:     newCache(),
		refresh:   refresh,
	}
}

func (c client) get(ctx context.Context, url string, auth login, headers map[string]string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+auth.token)
	req.Header.Set("Accept", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	response, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("usage request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		hint := ""
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			hint = "; sign in again using the provider CLI (token read from " + auth.source + ")"
		case http.StatusTooManyRequests:
			hint = "; rate limited; retry " + retryAfter(response.Header.Get("Retry-After"))
		}
		return httpError{status: response.StatusCode, hint: hint}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(target); err != nil {
		return fmt.Errorf("invalid usage response: %w", err)
	}
	return nil
}

type httpError struct {
	status int
	hint   string
}

func (e httpError) Error() string {
	return fmt.Sprintf("usage API returned HTTP %d%s", e.status, e.hint)
}

// temporary reports whether a failed fetch says nothing about the login and was not interrupted.
func temporary(err error) bool {
	if response, ok := errors.AsType[httpError](err); ok {
		return response.status == http.StatusTooManyRequests || response.status >= 500
	}
	return !errors.Is(err, context.Canceled)
}

// retryAfter reads a Retry-After value, which is either delay seconds or an HTTP date.
func retryAfter(value string) string {
	var wait time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = time.Until(at)
	}
	if wait <= 0 {
		return "later"
	}
	return "in " + countdown(wait)
}

// collect loads and fetches each provider independently, so a failure or a slow
// credential store, such as a Keychain unlock prompt, leaves the other's usage intact.
func (c client) collect(ctx context.Context, claude, codex func() login, now time.Time) report {
	var result report
	var wg sync.WaitGroup
	wg.Go(func() { result.Claude = c.usage(ctx, "claude", claude, c.claude, now) })
	wg.Go(func() { result.Codex = c.usage(ctx, "codex", codex, c.codex, now) })
	wg.Wait()
	return result
}

// usage shows a fresh cached snapshot without reading credentials, or fetches a new one.
// When fetching fails temporarily, it shows the same login's recent snapshot with the error.
func (c client) usage(ctx context.Context, provider string, load func() login, fetch func(context.Context, login) (snapshot, error), now time.Time) windows {
	cached, ok := c.cache.load(provider)
	if ok && !c.refresh && cached.within(freshFor, now) {
		if result, err := cached.windows(now); err == nil {
			return result
		}
	}
	auth := load()
	if auth.err != nil {
		return failed(auth.err)
	}
	latest, err := fetch(ctx, auth)
	if err != nil {
		if ok && temporary(err) && cached.Owner == auth.fingerprint() && cached.within(usableFor, now) {
			if result, cacheErr := cached.windows(now); cacheErr == nil {
				message := fmt.Sprintf("usage from %s ago; %v", countdown(now.Sub(cached.FetchedAt)), err)
				result.Error = &message
				return result
			}
		}
		return failed(err)
	}
	latest.FetchedAt, latest.Owner = now, auth.fingerprint()
	result, err := latest.windows(now)
	if err != nil {
		return failed(err)
	}
	c.cache.store(provider, latest)
	return result
}

func (c client) claude(ctx context.Context, auth login) (snapshot, error) {
	var data struct {
		FiveHour window `json:"five_hour"`
		SevenDay window `json:"seven_day"`
	}
	err := c.get(ctx, c.claudeURL, auth, map[string]string{"anthropic-beta": "oauth-2025-04-20"}, &data)
	return snapshot{FiveHour: data.FiveHour, SevenDay: data.SevenDay}, err
}

func (c client) codex(ctx context.Context, auth login) (snapshot, error) {
	var data struct {
		RateLimit struct {
			Primary   *codexWindow `json:"primary_window"`
			Secondary *codexWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := c.get(ctx, c.codexURL, auth, map[string]string{"ChatGPT-Account-Id": auth.account}, &data); err != nil {
		return snapshot{}, err
	}
	var result snapshot
	for _, raw := range []*codexWindow{data.RateLimit.Primary, data.RateLimit.Secondary} {
		if raw == nil {
			continue
		}
		w := window{"used_percent": nil, "resets_at": nil}
		if raw.UsedPercent != nil {
			w["used_percent"] = *raw.UsedPercent
		}
		if raw.ResetAt != nil {
			w["resets_at"] = time.Unix(*raw.ResetAt, 0).UTC().Format(time.RFC3339)
		}
		switch raw.Seconds {
		case 18000:
			result.FiveHour = w
		case 604800:
			result.SevenDay = w
		}
	}
	return result, nil
}
