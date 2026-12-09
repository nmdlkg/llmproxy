package providerquota

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeUsageCacheSharesLookupAndKeepsObservationOn429(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewClaudeUsageCache()
		start := time.Now()
		clock := start
		cache.now = func() time.Time { return clock }
		const payload = `{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":35,"resets_at":"2026-12-14T08:00:00Z"}}`
		credential := &coreauth.Auth{ID: "claude-a", Provider: "claude", Metadata: map[string]any{"access_token": "mock-token"}}
		var calls atomic.Int32
		release := make(chan struct{})
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.String() != ClaudeUsageURL || r.Header.Get("Authorization") != "Bearer mock-token" ||
				r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
				t.Error("unexpected provider request")
			}
			switch calls.Add(1) {
			case 1:
				<-release
			case 2:
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"0"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		cfg := &config.Config{}
		read := func() (ClaudeUsage, error) { return cache.Read(ctx, cfg, credential) }
		done := make(chan claudeUsageResult, 2)
		for range cap(done) {
			go func() {
				usage, err := read()
				done <- claudeUsageResult{usage, err}
			}()
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("concurrent lookups sent %d upstream requests", calls.Load())
		}
		close(release)
		for range cap(done) {
			result := <-done
			if result.err != nil || !result.usage.ObservedAt.Equal(start) || len(result.usage.Windows) != 2 || !result.usage.Windows[0].Inactive {
				t.Fatalf("first lookup = %+v", result)
			}
			*result.usage.Windows[0].UsedPercent = 99
		}
		clock = start.Add(claudeUsageTTL - time.Second)
		cached, err := read()
		if err != nil || calls.Load() != 1 || *cached.Windows[0].UsedPercent != 0 {
			t.Fatalf("cached lookup = %+v, err = %v, calls = %d", cached, err, calls.Load())
		}

		clock = start.Add(claudeUsageTTL)
		var retryAt time.Time
		for range 3 {
			usage, err := read()
			if retryAt.IsZero() {
				retryAt = usage.RetryAt
			}
			if !errors.Is(err, ErrUsageRateLimited) || calls.Load() != 2 || usage.StatusCode != http.StatusTooManyRequests ||
				retryAt.Before(clock.Add(claudeUsageTTL)) || !retryAt.Equal(usage.RetryAt) ||
				!start.Equal(usage.ObservedAt) || usage.LastSuccessBody != payload {
				t.Fatalf("rate limited lookup = %+v, err = %v, calls = %d", usage, err, calls.Load())
			}
		}

		clock = retryAt
		usage, err := read()
		if err != nil || calls.Load() != 3 || !clock.Equal(usage.ObservedAt) || !usage.RetryAt.IsZero() {
			t.Fatalf("lookup after backoff = %+v, err = %v, calls = %d", usage, err, calls.Load())
		}
	})
}

func TestClaudeUsageCacheExpiresAtWindowResetAndSeparatesReplacedCredentials(t *testing.T) {
	cache := NewClaudeUsageCache()
	now := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	credential := &coreauth.Auth{ID: "same-id", Provider: "claude", Metadata: map[string]any{"access_token": "mock-token"}}
	var calls int
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"five_hour":{"utilization":12,"resets_at":"2026-12-08T07:01:00Z"}}`))}, nil
	}))
	lookup := func(auth *coreauth.Auth) {
		t.Helper()
		if _, err := cache.Read(ctx, &config.Config{}, auth); err != nil {
			t.Fatal(err)
		}
	}
	lookup(credential)
	now = now.Add(time.Minute)
	lookup(credential)
	replaced := credential.Clone()
	replaced.CredentialVersion++
	lookup(replaced)
	if calls != 3 {
		t.Fatalf("upstream requests = %d, want new lookup at reset and again for replacement", calls)
	}
}
