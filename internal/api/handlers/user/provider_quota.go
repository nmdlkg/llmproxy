package user

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/authfiles"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/providerquota"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	providerQuotaCacheTTL       = 30 * time.Second
	providerQuotaParallel       = 4
	providerQuotaMaxCredentials = 32
)

var (
	errProviderQuotaBusy = errors.New("provider quota fetch budget is busy")

	// fetchProviderQuota is replaceable in package tests. The production
	// implementation only calls fixed provider endpoints.
	fetchProviderQuota = providerquota.Fetch
)

// providerQuotaCacheEntry stores only normalized, non-secret data. Keeping the
// cache at the handler level avoids repeating upstream calls during a dashboard
// refresh while preserving ownership checks on every request.
type providerQuotaCacheEntry struct {
	expiresAt time.Time
	account   providerQuotaAccount
}

type providerQuotaAccount struct {
	Label     string                `json:"label"`
	Provider  string                `json:"provider"`
	Status    string                `json:"status"`
	Error     string                `json:"error,omitempty"`
	Windows   []providerQuotaWindow `json:"windows"`
	FetchedAt time.Time             `json:"fetched_at,omitempty"`
	Stale     bool                  `json:"stale,omitempty"`
	RetryAt   *time.Time            `json:"retry_at,omitempty"`
}

type providerQuotaWindow = providerquota.Window

// GetProviderQuotas returns live quota windows for the authenticated user's
// owned OAuth credentials. It intentionally has no credential selector: the
// ownership filter is derived from the authenticated user and is applied
// before any provider request is made.
func (h *Handler) GetProviderQuotas(c *gin.Context) {
	user, _ := currentUser(c)
	accounts, truncated := h.providerQuotaAccounts(c.Request.Context(), user.ID)
	c.JSON(http.StatusOK, gin.H{
		"schema_version": 1,
		"accounts":       accounts,
		"truncated":      truncated,
	})
}

func (h *Handler) providerQuotaAccounts(ctx context.Context, userID string) ([]providerQuotaAccount, bool) {
	if h == nil || h.authManager == nil {
		return []providerQuotaAccount{}, false
	}
	auths := make([]*coreauth.Auth, 0)
	for _, auth := range h.authManager.List() {
		if auth == nil || authfiles.OwnerUserID(auth) != userID {
			continue
		}
		auths = append(auths, auth)
	}
	sort.Slice(auths, func(i, j int) bool {
		return strings.ToLower(auths[i].ID) < strings.ToLower(auths[j].ID)
	})
	truncated := len(auths) > providerQuotaMaxCredentials
	if truncated {
		auths = auths[:providerQuotaMaxCredentials]
	}

	accounts := make([]providerQuotaAccount, len(auths))
	h.quotaMu.Lock()
	cfg := h.cfg
	h.quotaMu.Unlock()
	var workers sync.WaitGroup
	for index, auth := range auths {
		base := providerQuotaAccountForAuth(auth)
		if base.Provider == "claude" && base.Status == "pending" && h.claudeUsage != nil {
			workers.Go(func() {
				usage, err := h.claudeUsage.Read(ctx, cfg, auth)
				base.Windows, base.FetchedAt = usage.Windows, usage.ObservedAt
				if !usage.RetryAt.IsZero() {
					base.RetryAt = &usage.RetryAt
				}
				base.Status = "ok"
				if err != nil {
					base.Status = "unavailable"
					base.Error = providerQuotaErrorCode(err)
					base.Stale = !usage.ObservedAt.IsZero()
				}
				accounts[index] = base
			})
			continue
		}
		cacheKey := providerQuotaCacheKey(userID, auth)
		if cached, ok := h.cachedProviderQuota(cacheKey); ok {
			accounts[index] = cached
			continue
		}
		if base.Status != "pending" {
			accounts[index] = base
			h.cacheProviderQuota(cacheKey, base)
			continue
		}

		workers.Add(1)
		go func(index int, auth *coreauth.Auth, base providerQuotaAccount, cacheKey string) {
			defer workers.Done()
			value, errFetch, _ := h.quotaFetches.Do(cacheKey, func() (any, error) {
				slots := h.providerQuotaFetchSlots()
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				default:
					return nil, errProviderQuotaBusy
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
				return fetchProviderQuota(ctx, cfg, auth)
			})
			if errFetch != nil {
				base.Status = "unavailable"
				base.Error = providerQuotaErrorCode(errFetch)
				accounts[index] = base
				if !providerQuotaTransientError(errFetch) {
					h.cacheProviderQuota(cacheKey, base)
				}
				return
			}
			windows, ok := value.([]providerQuotaWindow)
			if !ok {
				base.Status = "unavailable"
				base.Error = "upstream_unavailable"
				accounts[index] = base
				h.cacheProviderQuota(cacheKey, base)
				return
			}
			base.Status = "ok"
			base.Windows = windows
			base.FetchedAt = time.Now().UTC()
			accounts[index] = base
			h.cacheProviderQuota(cacheKey, base)
		}(index, auth, base, cacheKey)
	}
	workers.Wait()
	return accounts, truncated
}

func providerQuotaTransientError(err error) bool {
	return errors.Is(err, errProviderQuotaBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (h *Handler) providerQuotaFetchSlots() chan struct{} {
	if h == nil {
		return make(chan struct{}, providerQuotaParallel)
	}
	h.quotaSlotMu.Lock()
	defer h.quotaSlotMu.Unlock()
	if h.quotaFetchSlots == nil {
		h.quotaFetchSlots = make(chan struct{}, providerQuotaParallel)
	}
	return h.quotaFetchSlots
}

func providerQuotaAccountForAuth(auth *coreauth.Auth) providerQuotaAccount {
	account := providerQuotaAccount{
		Label:    providerQuotaLabel(auth),
		Provider: strings.ToLower(strings.TrimSpace(auth.Provider)),
		Status:   "unsupported",
		Windows:  []providerQuotaWindow{},
	}
	if auth.Disabled || auth.Status == coreauth.StatusDisabled {
		account.Status = "disabled"
		account.Error = "credential_disabled"
		return account
	}
	if account.Provider != "claude" && account.Provider != "codex" {
		account.Error = "provider_not_supported"
		return account
	}
	if auth.AuthKind() != coreauth.AuthKindOAuth {
		account.Error = "oauth_credential_required"
		return account
	}
	if auth.OAuthAccessToken() == "" {
		account.Status = "unavailable"
		account.Error = "missing_access_token"
		return account
	}
	account.Status = "pending"
	return account
}

func providerQuotaCacheKey(userID string, auth *coreauth.Auth) string {
	if auth == nil {
		return strings.TrimSpace(userID)
	}
	tokenHash := sha256.Sum256([]byte(auth.OAuthAccessToken()))
	return strings.Join([]string{
		strings.TrimSpace(userID),
		strings.TrimSpace(auth.ID),
		strings.ToLower(strings.TrimSpace(auth.Provider)),
		fmt.Sprintf("%x", tokenHash[:]),
	}, "\x00")
}

func (h *Handler) cachedProviderQuota(cacheKey string) (providerQuotaAccount, bool) {
	if h == nil {
		return providerQuotaAccount{}, false
	}
	h.quotaMu.Lock()
	defer h.quotaMu.Unlock()
	h.pruneProviderQuotaCacheLocked(time.Now())
	entry, ok := h.quotaCache[strings.TrimSpace(cacheKey)]
	if !ok || !time.Now().Before(entry.expiresAt) {
		if ok {
			delete(h.quotaCache, strings.TrimSpace(cacheKey))
		}
		return providerQuotaAccount{}, false
	}
	return cloneProviderQuotaAccount(entry.account), true
}

func (h *Handler) cacheProviderQuota(cacheKey string, account providerQuotaAccount) {
	if h == nil || strings.TrimSpace(cacheKey) == "" {
		return
	}
	h.quotaMu.Lock()
	defer h.quotaMu.Unlock()
	h.pruneProviderQuotaCacheLocked(time.Now())
	if h.quotaCache == nil {
		h.quotaCache = make(map[string]providerQuotaCacheEntry)
	}
	h.quotaCache[strings.TrimSpace(cacheKey)] = providerQuotaCacheEntry{
		expiresAt: time.Now().Add(providerQuotaCacheTTL),
		account:   cloneProviderQuotaAccount(account),
	}
}

func (h *Handler) pruneProviderQuotaCacheLocked(now time.Time) {
	if h == nil || len(h.quotaCache) == 0 {
		return
	}
	for key, entry := range h.quotaCache {
		if !now.Before(entry.expiresAt) {
			delete(h.quotaCache, key)
		}
	}
}

func cloneProviderQuotaAccount(account providerQuotaAccount) providerQuotaAccount {
	clone := account
	clone.Windows = append([]providerQuotaWindow(nil), account.Windows...)
	return clone
}

func providerQuotaErrorCode(err error) string {
	switch {
	case errors.Is(err, providerquota.ErrUnsupported):
		return "provider_not_supported"
	case errors.Is(err, providerquota.ErrNoToken):
		return "missing_access_token"
	case errors.Is(err, providerquota.ErrUsageRateLimited):
		return "rate_limited"
	case errors.Is(err, errProviderQuotaBusy):
		return "busy"
	case errors.Is(err, context.Canceled):
		return "request_cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "request_deadline_exceeded"
	default:
		return "upstream_unavailable"
	}
}

func providerQuotaLabel(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if email, ok := auth.Metadata["email"].(string); ok {
			if email = strings.TrimSpace(email); email != "" {
				return email
			}
		}
	}
	if auth.FileName != "" {
		return auth.FileName
	}
	return auth.Provider
}
