package providerquota

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestProviderQuotaParsersNormalizeFiveHourAndWeeklyWindows(t *testing.T) {
	claude, errClaude := parseClaudeProviderQuota([]byte(`{
		"five_hour":{"utilization":12,"resets_at":"2026-08-20T17:00:00Z"},
		"seven_day":{"utilization":31,"resets_at":"2026-08-25T12:00:00Z"}
	}`))
	if errClaude != nil {
		t.Fatalf("parseClaudeProviderQuota() error = %v", errClaude)
	}
	if len(claude) != 2 || claude[0].Name != "5h" || claude[1].Name != "weekly" {
		t.Fatalf("Claude windows = %#v, want 5h and weekly", claude)
	}
	if *claude[0].UsedPercent != 12 || *claude[0].RemainingPercent != 88 {
		t.Fatalf("Claude five-hour percentages = %#v, want 12/88", claude[0])
	}

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	codex, errCodex := parseCodexProviderQuotaAt([]byte(`{
		"rate_limit":{
			"primary_window":{"used_percent":"31","limit_window_seconds":"604800","reset_at":1787659200},
			"secondary_window":{"used_percent":12,"window_minutes":300,"reset_after_seconds":60}
		}
	}`), now)
	if errCodex != nil {
		t.Fatalf("parseCodexProviderQuotaAt() error = %v", errCodex)
	}
	if len(codex) != 2 || codex[0].Name != "weekly" || codex[1].Name != "5h" {
		t.Fatalf("Codex windows = %#v, want weekly and 5h", codex)
	}
	if codex[1].WindowSeconds != 5*60*60 || codex[1].ResetAt == nil || !codex[1].ResetAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("Codex secondary window = %#v, want 5h/reset-after", codex[1])
	}
}

func TestProviderQuotaParsersRejectTrailingGarbageAndOutOfRangeTimes(t *testing.T) {
	for raw, wantOK := range map[string]bool{
		`12`:           true,
		`"12%"`:        true,
		`" 12 % "`:     true,
		`"12abc"`:      false,
		`"12%garbage"`: false,
		`"101%"`:       false,
		`"NaN"`:        false,
	} {
		if _, ok := quotaPercent([]byte(raw)); ok != wantOK {
			t.Errorf("quotaPercent(%s) ok = %v, want %v", raw, ok, wantOK)
		}
	}

	for value, wantOK := range map[string]bool{
		"946684800":   true,  // 2000-01-01
		"4102444799":  true,  // just before 2100-01-01
		"946684799":   false, // before the lower bound
		"4102444800":  false, // at the upper bound
		"1787659200x": false,
	} {
		if _, ok := parseQuotaUnix(value); ok != wantOK {
			t.Errorf("parseQuotaUnix(%q) ok = %v, want %v", value, ok, wantOK)
		}
	}
}

func TestCodexProviderQuotaNamesMissingDurationsByWindowKey(t *testing.T) {
	windows, errParse := parseCodexProviderQuotaAt([]byte(`{
		"rate_limit":{
			"primary_window":{"used_percent":12,"reset_after_seconds":60},
			"secondary_window":{"used_percent":31,"reset_after_seconds":120}
		}
	}`), time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC))
	if errParse != nil {
		t.Fatalf("parseCodexProviderQuotaAt() error = %v", errParse)
	}
	if len(windows) != 2 || windows[0].Name != "5h" || windows[1].Name != "weekly" {
		t.Fatalf("windows = %#v, want primary=5h and secondary=weekly fallback names", windows)
	}
}

func TestProviderQuotaAccountIDUsesCodexIDTokenClaim(t *testing.T) {
	claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-from-claim"}}`
	token := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
	auth := &coreauth.Auth{Metadata: map[string]any{"id_token": token}}
	if got := providerQuotaAccountID(auth); got != "acct-from-claim" {
		t.Fatalf("providerQuotaAccountID() = %q, want acct-from-claim", got)
	}
}

func TestProviderQuotaFetchDoesNotFollowRedirects(t *testing.T) {
	var calls atomic.Int32
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		if request.Header.Get("Authorization") != "Bearer quota-secret" {
			t.Fatalf("authorization header = %q, want bearer token on fixed host", request.Header.Get("Authorization"))
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://attacker.invalid/collect"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    request,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
	auth := &coreauth.Auth{
		Provider: "codex",
		Metadata: map[string]any{"access_token": "quota-secret"},
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindOAuth,
		},
	}
	if _, errFetch := Fetch(ctx, &config.Config{}, auth); errFetch == nil {
		t.Fatal("Fetch() error = nil, want redirect status error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("round trip calls = %d, want one request with redirect rejected", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
