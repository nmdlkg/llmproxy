package providerquota

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"golang.org/x/sync/singleflight"
)

const (
	claudeUsageTTL        = 5 * time.Minute
	claudeUsageMaxBackoff = 30 * time.Minute
	claudeUsageMaxEntries = 512
)

var ErrUsageRateLimited = errors.New("Claude Usage endpoint is rate limited")

// ClaudeUsage contains the latest lookup outcome and, if available, the last
// successful observation. A failed lookup never changes ObservedAt or Windows.
type ClaudeUsage struct {
	StatusCode      int
	Header          http.Header
	Body            string
	Windows         []Window
	ObservedAt      time.Time
	RetryAt         time.Time
	LastSuccessBody string
}

type claudeUsageKey struct {
	id      string
	epoch   uint64
	version uint64
	token   [32]byte
	proxy   [32]byte
}

type claudeUsageEntry struct {
	observation ClaudeUsage
	freshUntil  time.Time
	throttle    ClaudeUsage
	backoff     time.Duration
	updatedAt   time.Time
}

// ClaudeUsageCache shares fixed-endpoint Usage reads within one proxy instance.
type ClaudeUsageCache struct {
	mu      sync.Mutex
	entries map[claudeUsageKey]claudeUsageEntry
	lookups singleflight.Group
	slots   chan struct{}
	now     func() time.Time
}

func NewClaudeUsageCache() *ClaudeUsageCache {
	return &ClaudeUsageCache{
		entries: make(map[claudeUsageKey]claudeUsageEntry),
		slots:   make(chan struct{}, 4),
		now:     time.Now,
	}
}

func (c *ClaudeUsageCache) Read(ctx context.Context, cfg *config.Config, credential *coreauth.Auth) (ClaudeUsage, error) {
	if err := ctx.Err(); err != nil {
		return ClaudeUsage{}, err
	}
	if credential == nil || !strings.EqualFold(strings.TrimSpace(credential.Provider), "claude") || credential.AuthKind() != coreauth.AuthKindOAuth {
		return ClaudeUsage{}, ErrUnsupported
	}
	token := credential.OAuthAccessToken()
	if token == "" {
		return ClaudeUsage{}, ErrNoToken
	}
	proxy := strings.TrimSpace(credential.ProxyURL)
	if proxy == "" && cfg != nil {
		proxy = strings.TrimSpace(cfg.ProxyURL)
	}
	key := claudeUsageKey{
		id: credential.ID, epoch: credential.RegistrationEpoch, version: credential.CredentialVersion,
		token: sha256.Sum256([]byte(token)), proxy: sha256.Sum256([]byte(proxy)),
	}
	flightKey := key.id + "\x00" + strconv.FormatUint(key.epoch, 10) + "\x00" +
		strconv.FormatUint(key.version, 10) + "\x00" + string(key.token[:]) + string(key.proxy[:])
	completed := c.lookups.DoChan(flightKey, func() (any, error) {
		return c.read(ctx, cfg, credential, key, token), nil
	})
	select {
	case <-ctx.Done():
		return ClaudeUsage{}, ctx.Err()
	case outcome := <-completed:
		result := outcome.Val.(claudeUsageResult)
		return cloneClaudeUsage(result.usage), result.err
	}
}

type claudeUsageResult struct {
	usage ClaudeUsage
	err   error
}

func (c *ClaudeUsageCache) read(ctx context.Context, cfg *config.Config, credential *coreauth.Auth, key claudeUsageKey, token string) claudeUsageResult {
	c.mu.Lock()
	entry := c.entries[key]
	c.mu.Unlock()
	now := c.now()
	if now.Before(entry.throttle.RetryAt) {
		return claudeUsageResult{entry.throttle, ErrUsageRateLimited}
	}
	if now.Before(entry.freshUntil) && (cfg == nil || now.Sub(entry.observation.ObservedAt) <= cfg.Tenancy.SharedQuotaMaxAge()) {
		return claudeUsageResult{usage: entry.observation}
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return claudeUsageResult{err: ctx.Err()}
	}
	observedAt := c.now()
	response, errFetch := fetchResponse(ctx, cfg, credential, ClaudeUsageURL, token, "claude")
	result := ClaudeUsage{
		StatusCode: response.status, Header: response.header, Body: string(response.body),
		Windows: entry.observation.Windows, ObservedAt: entry.observation.ObservedAt,
		LastSuccessBody: entry.observation.Body,
	}
	entry.updatedAt = c.now()
	if response.status == http.StatusTooManyRequests {
		entry.backoff = min(max(entry.backoff*2, claudeUsageTTL), claudeUsageMaxBackoff)
		jitter := time.Duration(key.token[0]) * (30 * time.Second) / 256
		result.RetryAt = maxRetryAt(entry.updatedAt, entry.backoff+jitter, response.header.Get("Retry-After"))
		entry.throttle = result
		c.store(key, entry)
		return claudeUsageResult{result, ErrUsageRateLimited}
	}
	if errFetch != nil {
		return claudeUsageResult{result, errFetch}
	}
	windows, errParse := response.windows("claude")
	if errParse != nil {
		return claudeUsageResult{result, errParse}
	}
	result.Windows, result.ObservedAt, result.LastSuccessBody = windows, observedAt, ""
	entry.observation = result
	entry.freshUntil = observedAt.Add(claudeUsageTTL)
	for _, window := range windows {
		if window.ResetAt != nil {
			reset := *window.ResetAt
			if !reset.After(observedAt) {
				reset = observedAt.Add(time.Minute)
			}
			if reset.Before(entry.freshUntil) {
				entry.freshUntil = reset
			}
		}
	}
	entry.throttle, entry.backoff = ClaudeUsage{}, 0
	c.store(key, entry)
	return claudeUsageResult{usage: result}
}

func (c *ClaudeUsageCache) store(key claudeUsageKey, entry claudeUsageEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= claudeUsageMaxEntries {
		var oldestKey claudeUsageKey
		var oldest time.Time
		for candidate, value := range c.entries {
			if oldest.IsZero() || value.updatedAt.Before(oldest) {
				oldestKey, oldest = candidate, value.updatedAt
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[key] = entry
}

func maxRetryAt(now time.Time, backoff time.Duration, header string) time.Time {
	retry := now.Add(backoff)
	if seconds, err := strconv.ParseInt(strings.TrimSpace(header), 10, 32); err == nil && seconds >= 0 {
		if upstream := now.Add(time.Duration(seconds) * time.Second); upstream.After(retry) {
			return upstream
		}
	} else if upstream, err := http.ParseTime(header); err == nil && upstream.After(retry) {
		return upstream
	}
	return retry
}

func cloneClaudeUsage(usage ClaudeUsage) ClaudeUsage {
	usage.Header = usage.Header.Clone()
	windows := make([]Window, len(usage.Windows))
	for i, window := range usage.Windows {
		windows[i] = window
		if window.UsedPercent != nil {
			windows[i].UsedPercent = new(*window.UsedPercent)
		}
		if window.RemainingPercent != nil {
			windows[i].RemainingPercent = new(*window.RemainingPercent)
		}
		if window.ResetAt != nil {
			windows[i].ResetAt = new(*window.ResetAt)
		}
	}
	usage.Windows = windows
	return usage
}
