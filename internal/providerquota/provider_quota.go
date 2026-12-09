// Package providerquota fetches and normalizes account quota from OAuth providers.
package providerquota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	providerQuotaBodyLimit = 1 << 20

	ClaudeUsageURL        = "https://api.anthropic.com/api/oauth/usage"
	codexProviderQuotaURL = "https://chatgpt.com/backend-api/wham/usage"
)

var (
	ErrUnsupported = errors.New("provider quota is not supported")
	ErrNoToken     = errors.New("provider quota credential has no access token")
)

// Window is a normalized quota window returned by the provider.
type Window struct {
	Name             string     `json:"name"`
	WindowSeconds    int64      `json:"window_seconds,omitempty"`
	UsedPercent      *float64   `json:"used_percent,omitempty"`
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	ResetAt          *time.Time `json:"reset_at,omitempty"`
	Inactive         bool       `json:"-"`
}

// Fetch reads the current account quota from the fixed OAuth provider endpoint.
func Fetch(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]Window, error) {
	if auth == nil {
		return nil, ErrUnsupported
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	var endpoint string
	switch provider {
	case "claude":
		endpoint = ClaudeUsageURL
	case "codex":
		endpoint = codexProviderQuotaURL
	default:
		return nil, ErrUnsupported
	}
	token := auth.OAuthAccessToken()
	if token == "" {
		return nil, ErrNoToken
	}
	response, errFetch := fetchResponse(ctx, cfg, auth, endpoint, token, provider)
	if errFetch != nil {
		return nil, errFetch
	}
	return response.windows(provider)
}

type usageResponse struct {
	status int
	header http.Header
	body   []byte
}

func fetchResponse(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, endpoint, token, provider string) (usageResponse, error) {
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errRequest != nil {
		return usageResponse{}, errRequest
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	if provider == "claude" {
		request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else {
		request.Header.Set("Originator", "codex_cli_rs")
		request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
		if accountID := providerQuotaAccountID(auth); accountID != "" {
			request.Header.Set("Chatgpt-Account-Id", accountID)
		}
	}
	client := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	// Do not send the bearer token to a redirected host or an open redirect.
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, errDo := client.Do(request)
	if errDo != nil {
		return usageResponse{}, errDo
	}
	defer func() {
		_ = response.Body.Close()
	}()
	result := usageResponse{status: response.StatusCode, header: response.Header}
	if provider != "claude" && (result.status < http.StatusOK || result.status >= http.StatusMultipleChoices) {
		return result, nil
	}
	body, errRead := io.ReadAll(io.LimitReader(response.Body, providerQuotaBodyLimit+1))
	if errRead != nil {
		return result, errRead
	}
	if len(body) > providerQuotaBodyLimit {
		return result, errors.New("provider quota response too large")
	}
	result.body = body
	return result, nil
}

func (r usageResponse) windows(provider string) ([]Window, error) {
	if r.status < http.StatusOK || r.status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("provider quota upstream status %d", r.status)
	}
	if provider == "claude" {
		return parseClaudeProviderQuota(r.body)
	}
	return parseCodexProviderQuotaAt(r.body, time.Now().UTC())
}

func providerQuotaAccountID(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if accountID, ok := auth.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		return strings.TrimSpace(accountID)
	}
	if token, ok := auth.Metadata["id_token"].(string); ok && strings.TrimSpace(token) != "" {
		claims, errParse := codexauth.ParseJWTToken(strings.TrimSpace(token))
		if errParse == nil && claims != nil {
			return strings.TrimSpace(claims.CodexAuthInfo.ChatgptAccountID)
		}
	}
	return ""
}

func parseClaudeProviderQuota(body []byte) ([]Window, error) {
	var root map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &root); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	windows := make([]Window, 0, 2)
	for _, candidate := range []struct {
		key     string
		name    string
		seconds int64
	}{
		{key: "five_hour", name: "5h", seconds: int64(5 * time.Hour / time.Second)},
		{key: "seven_day", name: "weekly", seconds: int64(7 * 24 * time.Hour / time.Second)},
	} {
		raw, ok := root[candidate.key]
		if !ok || string(raw) == "null" {
			continue
		}
		var values map[string]json.RawMessage
		if errUnmarshal := json.Unmarshal(raw, &values); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		window := Window{Name: candidate.name, WindowSeconds: candidate.seconds}
		if value, ok := quotaPercent(values["utilization"]); ok {
			window.UsedPercent = float64Pointer(value)
			remaining := 100 - value
			window.RemainingPercent = float64Pointer(remaining)
		}
		if reset, ok := quotaTime(values["resets_at"]); ok {
			window.ResetAt = timePointer(reset)
		}
		window.Inactive = candidate.key == "five_hour" && window.UsedPercent != nil &&
			*window.UsedPercent == 0 && string(values["resets_at"]) == "null"
		windows = append(windows, window)
	}
	if len(windows) == 0 {
		return nil, errors.New("provider quota response has no supported windows")
	}
	return windows, nil
}

func parseCodexProviderQuotaAt(body []byte, now time.Time) ([]Window, error) {
	var root map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &root); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	rateLimit := root
	if raw, ok := root["rate_limit"]; ok {
		if errUnmarshal := json.Unmarshal(raw, &rateLimit); errUnmarshal != nil {
			return nil, errUnmarshal
		}
	}
	windows := make([]Window, 0, 2)
	for _, key := range []string{"primary_window", "secondary_window"} {
		raw, ok := rateLimit[key]
		if !ok || string(raw) == "null" {
			continue
		}
		var values map[string]json.RawMessage
		if errUnmarshal := json.Unmarshal(raw, &values); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		seconds := quotaInt64(values["limit_window_seconds"])
		if seconds <= 0 {
			seconds = quotaInt64(values["window_seconds"])
		}
		if seconds <= 0 {
			seconds = quotaInt64(values["window_minutes"]) * 60
		}
		name := codexQuotaWindowName(key, seconds)
		window := Window{Name: name, WindowSeconds: seconds}
		if value, ok := quotaPercent(values["used_percent"]); ok {
			window.UsedPercent = float64Pointer(value)
			window.RemainingPercent = float64Pointer(100 - value)
		}
		if reset, ok := quotaTime(values["reset_at"]); ok {
			window.ResetAt = timePointer(reset)
		} else if after := quotaInt64(values["reset_after_seconds"]); after > 0 {
			reset := now.Add(time.Duration(after) * time.Second).UTC()
			window.ResetAt = timePointer(reset)
		}
		windows = append(windows, window)
	}
	if len(windows) == 0 {
		return nil, errors.New("provider quota response has no supported windows")
	}
	return windows, nil
}

func codexQuotaWindowName(key string, seconds int64) string {
	switch {
	case seconds >= int64(5*24*60*60):
		return "weekly"
	case seconds >= int64(4*60*60) && seconds <= int64(6*60*60):
		return "5h"
	case key == "primary_window":
		return "5h"
	default:
		return "weekly"
	}
}

func quotaPercent(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var value float64
	if json.Unmarshal(raw, &value) == nil {
		return validQuotaPercent(value)
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return 0, false
	}
	text = strings.TrimSpace(text)
	if strings.HasSuffix(text, "%") {
		text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	}
	if text == "" {
		return 0, false
	}
	parsed, errParse := strconv.ParseFloat(text, 64)
	if errParse != nil {
		return 0, false
	}
	return validQuotaPercent(parsed)
}

func validQuotaPercent(value float64) (float64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 100 {
		return 0, false
	}
	return value, true
}

func quotaInt64(raw json.RawMessage) int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var value int64
	if json.Unmarshal(raw, &value) == nil && value > 0 {
		return value
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, errParse := strconv.ParseInt(strings.TrimSpace(text), 10, 64); errParse == nil && parsed > 0 {
			return parsed
		}
	}
	var floatValue float64
	if json.Unmarshal(raw, &floatValue) == nil && floatValue > 0 && floatValue <= math.MaxInt64 {
		return int64(floatValue)
	}
	return 0
}

func quotaTime(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		text = strings.TrimSpace(text)
		if text == "" {
			return time.Time{}, false
		}
		if parsed, errParse := time.Parse(time.RFC3339Nano, text); errParse == nil {
			return validQuotaTime(parsed.UTC())
		}
		if seconds, ok := parseQuotaUnix(text); ok {
			return seconds, true
		}
		return time.Time{}, false
	}
	var number float64
	if json.Unmarshal(raw, &number) == nil && number > 0 && !math.IsNaN(number) && !math.IsInf(number, 0) {
		return quotaUnixTime(number)
	}
	return time.Time{}, false
}

func parseQuotaUnix(value string) (time.Time, bool) {
	number, errParse := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if errParse != nil || number <= 0 || math.IsNaN(number) || math.IsInf(number, 0) {
		return time.Time{}, false
	}
	return quotaUnixTime(number)
}

func quotaUnixTime(number float64) (time.Time, bool) {
	if number > 1e12 {
		number /= 1000
	}
	minimum := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	maximum := time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)
	minimumUnix := float64(minimum.Unix())
	maximumUnix := float64(maximum.Unix())
	if number < minimumUnix || number >= maximumUnix {
		return time.Time{}, false
	}
	return validQuotaTime(time.Unix(int64(number), 0).UTC())
}

func validQuotaTime(value time.Time) (time.Time, bool) {
	minimum := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	maximum := time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)
	if value.Before(minimum) || !value.Before(maximum) {
		return time.Time{}, false
	}
	return value.UTC(), true
}

func float64Pointer(value float64) *float64 { return &value }

func timePointer(value time.Time) *time.Time { return &value }
