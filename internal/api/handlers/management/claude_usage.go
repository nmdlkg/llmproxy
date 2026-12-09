package management

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/providerquota"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) SetClaudeUsageCache(cache *providerquota.ClaudeUsageCache) {
	h.claudeUsage = cache
}

func (h *Handler) cachedClaudeUsageCall(c *gin.Context, credential *coreauth.Auth, method, target, proxyOverride string, request apiCallRequest) bool {
	if !c.GetBool(ConfigV8ContextKey) || h.claudeUsage == nil || method != http.MethodGet || target != providerquota.ClaudeUsageURL ||
		proxyOverride != "" || request.Data != "" || credential == nil ||
		!strings.EqualFold(credential.Provider, "claude") || credential.AuthKind() != coreauth.AuthKindOAuth ||
		!isStandardClaudeUsageRead(request.Header) {
		return false
	}
	h.mu.Lock()
	cfg := h.cfg
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(c.Request.Context(), defaultAPICallTimeout)
	defer cancel()
	usage, _ := h.claudeUsage.Read(ctx, cfg, credential)
	if usage.StatusCode == 0 {
		if credential.OAuthAccessToken() == "" {
			return false
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "request failed"})
		return true
	}
	response := gin.H{
		"status_code": usage.StatusCode, "header": usage.Header, "body": usage.Body,
	}
	if !usage.ObservedAt.IsZero() {
		response["usage_observed_at"] = usage.ObservedAt
	}
	if !usage.RetryAt.IsZero() {
		if usage.Header == nil {
			usage.Header = make(http.Header)
			response["header"] = usage.Header
		}
		delay := max(time.Until(usage.RetryAt), 0)
		retrySeconds := int64(delay / time.Second)
		if delay%time.Second != 0 {
			retrySeconds++
		}
		usage.Header.Set("Retry-After", strconv.FormatInt(retrySeconds, 10))
		response["usage_retry_at"] = usage.RetryAt
	}
	if usage.LastSuccessBody != "" {
		response["usage_last_success_body"] = usage.LastSuccessBody
	}
	c.JSON(http.StatusOK, response)
	return true
}

func isStandardClaudeUsageRead(headers map[string]string) bool {
	hasAuthorization := false
	seen := make(map[string]struct{}, len(headers))
	for k, v := range headers {
		key := http.CanonicalHeaderKey(k)
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
		switch key {
		case "Authorization":
			hasAuthorization = v == "Bearer $TOKEN$"
		case "Anthropic-Beta":
			if v != "oauth-2025-04-20" {
				return false
			}
		case "Accept", "Content-Type":
			if v != "application/json" {
				return false
			}
		case "User-Agent":
			if !strings.HasPrefix(v, "claude-cli/") {
				return false
			}
		default:
			return false
		}
	}
	return hasAuthorization
}
