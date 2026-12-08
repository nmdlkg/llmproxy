package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/providerquota"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestV8APICallSharesClaudeUsageBackoff(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	credential, err := manager.Register(context.Background(), &coreauth.Auth{
		ID: "claude-test", Provider: "claude", Metadata: map[string]any{"access_token": "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: &config.Config{}, authManager: manager}
	h.SetClaudeUsageCache(providerquota.NewClaudeUsageCache())
	requests := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != providerquota.ClaudeUsageURL || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("provider request did not use the selected account")
		}
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"0"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error"}}`)),
		}, nil
	})
	router := gin.New()
	router.POST("/v8/management/requests/api-call", func(c *gin.Context) {
		c.Set(ConfigV8ContextKey, true)
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "cliproxy.roundtripper", transport))
		h.APICall(c)
	})
	payload := `{"auth_index":"` + credential.EnsureIndex() + `","method":"GET","url":"` + providerquota.ClaudeUsageURL + `","header":{"Authorization":"Bearer $TOKEN$","User-Agent":"claude-cli/2.1.280 (external, cli)","Content-Type":"application/json","Anthropic-Beta":"oauth-2025-04-20"}}`
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v8/management/requests/api-call", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var response struct {
			StatusCode int         `json:"status_code"`
			Header     http.Header `json:"header"`
			RetryAt    string      `json:"usage_retry_at"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		retryAfter := response.Header.Get("Retry-After")
		if rec.Code != http.StatusOK || response.StatusCode != http.StatusTooManyRequests ||
			retryAfter == "" || retryAfter == "0" || response.RetryAt == "" {
			t.Fatalf("API call returned HTTP %d, response %+v", rec.Code, response)
		}
	}
	if requests != 1 {
		t.Fatalf("sent %d Usage requests, want one", requests)
	}
}
