package auth

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
)

const ShareCapPercentMetadataKey = "share_cap_percent"

type ShareCapPercent int

func (p ShareCapPercent) Valid() bool {
	return p == 50 || p == 75 || p == 100
}

func (a *Auth) ShareCapPercent() ShareCapPercent {
	raw, exists := a.Metadata[ShareCapPercentMetadataKey]
	if !exists {
		return 100
	}
	var cap ShareCapPercent
	switch value := raw.(type) {
	case int:
		cap = ShareCapPercent(value)
	case float64:
		cap = ShareCapPercent(value)
		if float64(cap) != value {
			return 0
		}
	case json.Number:
		integer, errParse := value.Int64()
		if errParse != nil || integer < 50 || integer > 100 {
			return 0
		}
		cap = ShareCapPercent(integer)
	}
	if !cap.Valid() {
		return 0
	}
	return cap
}

func (a *Auth) OwnerUserID() string {
	if a == nil {
		return ""
	}
	if owner, _ := a.Metadata["owner_user_id"].(string); strings.TrimSpace(owner) != "" {
		return strings.TrimSpace(owner)
	}
	return strings.TrimSpace(a.Attributes["owner_user_id"])
}

func (a *Auth) Shared() bool {
	switch shared := a.Metadata["shared"].(type) {
	case bool:
		return shared
	case string:
		parsed, _ := strconv.ParseBool(strings.TrimSpace(shared))
		return parsed
	}
	shared, _ := strconv.ParseBool(strings.TrimSpace(a.Attributes["shared"]))
	return shared
}

const (
	sharingObservationMaxAge = internalconfig.DefaultSharedQuotaObservationMaxAge
	weeklySharingPeriod      = 7 * 24 * time.Hour
	shortSharingPeriod       = 5 * time.Hour
)

type sharingWindow struct {
	period       time.Duration
	resetAt      time.Time
	usedFraction float64
	inactive     bool
}

func (w sharingWindow) isCurrent(now time.Time) bool {
	return (w.inactive || w.resetAt.After(now)) && w.usedFraction >= 0 && w.usedFraction <= 1
}

func currentSharingObservation(observedAt, now time.Time, maxAge time.Duration) bool {
	return !observedAt.IsZero() && !now.Before(observedAt) && now.Sub(observedAt) <= maxAge
}

func (m *Manager) sharedQuotaObservationMaxAge() time.Duration {
	if m != nil {
		if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil {
			return cfg.Tenancy.SharedQuotaMaxAge()
		}
	}
	return sharingObservationMaxAge
}

func (w sharingWindow) hasSurplus(cap ShareCapPercent, now time.Time) bool {
	if w.inactive {
		return w.usedFraction == 0
	}
	untilReset := w.resetAt.Sub(now)
	if untilReset <= 0 || !(w.usedFraction >= 0 && w.usedFraction < 1) {
		return false
	}
	timeLeft := math.Min(1, float64(untilReset)/float64(w.period))
	ownerReserve := (1 - float64(cap)/100) * timeLeft
	return w.usedFraction < 1-ownerReserve
}

// AllowsRequestSharing checks whether the tenant may use this local credential.
func (a *Auth) AllowsRequestSharing(ctx context.Context) bool {
	tenant, _ := constant.TenantFromContext(ctx)
	return a.allowsSharing(tenant.ID, time.Now())
}

// AllowsRequestSharing checks the credential using the manager's current quota age policy.
func (m *Manager) AllowsRequestSharing(ctx context.Context, a *Auth) bool {
	tenant, _ := constant.TenantFromContext(ctx)
	return a.allowsSharingWithMaxAge(tenant.ID, time.Now(), m.sharedQuotaObservationMaxAge())
}

func (a *Auth) allowsSharing(userID string, now time.Time) bool {
	return a.allowsSharingWithMaxAge(userID, now, sharingObservationMaxAge)
}

func (a *Auth) allowsSharingWithMaxAge(userID string, now time.Time, maxAge time.Duration) bool {
	owner := a.OwnerUserID()
	if owner == "" || owner == userID {
		return true
	}
	cap := a.ShareCapPercent()
	if !a.Shared() || !cap.Valid() {
		return false
	}
	weekly, short, current := a.currentSharingWindows(now, maxAge)
	return current && weekly.hasSurplus(cap, now) && (short.period == 0 || short.hasSurplus(cap, now))
}

func (a *Auth) currentSharingWindows(now time.Time, maxAge time.Duration) (weekly, short sharingWindow, current bool) {
	var activeObservedAt, shortObservedAt time.Time
	if quota := a.sharedProviderQuota; quota != nil {
		short, shortObservedAt = quota.short, quota.shortObservedAt
		if currentSharingObservation(quota.observedAt, now, maxAge) {
			activeObservedAt = quota.observedAt
			weekly = quota.weekly
		}
	}
	if passive := a.readSharingQuotaHeaders(); passive != nil {
		if passive.invalid && passive.isCurrent(now, activeObservedAt, maxAge) {
			return weekly, short, false
		}
		if passive.weekly.isCurrent(now, activeObservedAt, maxAge) {
			weekly = passive.weekly.window
		}
		if !passive.short.observedAt.Before(shortObservedAt) && !passive.short.observedAt.IsZero() {
			short, shortObservedAt = passive.short.window, passive.short.observedAt
		}
	}
	return weekly, short, weekly.isCurrent(now) && (short.period == 0 ||
		(currentSharingObservation(shortObservedAt, now, maxAge) && short.isCurrent(now)))
}

// Passive signals are retained per period for sharing. A later short-only
// response cannot erase a newer weekly watermark and revive older surplus.
type sharingHeaderWindows struct {
	observedAt time.Time
	invalid    bool
	weekly     sharingWindowObservation
	short      sharingWindowObservation
}

type sharingWindowObservation struct {
	observedAt time.Time
	window     sharingWindow
}

func (q sharingHeaderWindows) isCurrent(now, since time.Time, maxAge time.Duration) bool {
	return currentSharingObservation(q.observedAt, now, maxAge) && !q.observedAt.Before(since)
}

func (o sharingWindowObservation) isCurrent(now, since time.Time, maxAge time.Duration) bool {
	return currentSharingObservation(o.observedAt, now, maxAge) && !o.observedAt.Before(since)
}

func (a *Auth) readSharingQuotaHeaders() *sharingHeaderWindows {
	observedAt := a.Quota.ObservedAt
	cached := a.sharedQuotaHeaders
	if observedAt.IsZero() || observedAt.Before(a.sharedQuotaSince) ||
		(cached != nil && !observedAt.After(cached.observedAt)) {
		return cached
	}
	get := func(name string) string {
		return a.Quota.Signals[http.CanonicalHeaderKey(name)]
	}
	windows, known := sharingWindows(a.Provider, observedAt, get)
	if known && len(windows) == 0 {
		return cached
	}
	next := &sharingHeaderWindows{observedAt: observedAt, invalid: !known}
	if cached != nil {
		next.weekly, next.short = cached.weekly, cached.short
	}
	for _, window := range windows {
		dst := &next.short
		if window.period == weeklySharingPeriod {
			dst = &next.weekly
		}
		if dst.observedAt.Equal(observedAt) {
			// An ambiguous same-period passive reading must not open sharing.
			dst.window.usedFraction = math.NaN()
			continue
		}
		*dst = sharingWindowObservation{observedAt: observedAt, window: window}
	}
	return next
}

func sharingWindows(provider string, observedAt time.Time, get func(string) string) ([]sharingWindow, bool) {
	var windows []sharingWindow
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		for _, spec := range []struct {
			label  string
			period time.Duration
		}{{"7d", weeklySharingPeriod}, {"5h", shortSharingPeriod}} {
			prefix := "anthropic-ratelimit-unified-" + spec.label + "-"
			utilization, reset := get(prefix+"utilization"), get(prefix+"reset")
			if utilization != "" || reset != "" {
				windows = append(windows, sharingWindow{
					period: spec.period, resetAt: sharingResetAt(reset), usedFraction: sharingUtilization(utilization),
				})
			}
		}
	case "codex":
		for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
			minutes := get(prefix + "window-minutes")
			used, absolute, relative := get(prefix+"used-percent"), get(prefix+"reset-at"), get(prefix+"reset-after-seconds")
			if minutes == "" && used == "" && absolute == "" && relative == "" {
				continue
			}
			value, errMinutes := strconv.Atoi(minutes)
			if errMinutes != nil || value <= 0 {
				return nil, false
			}
			if value != int(weeklySharingPeriod/time.Minute) && value != int(shortSharingPeriod/time.Minute) {
				continue
			}
			period := time.Duration(value) * time.Minute
			resetAt := sharingResetAt(absolute)
			if resetAt.IsZero() {
				seconds, errSeconds := strconv.ParseInt(relative, 10, 64)
				if errSeconds == nil && seconds >= 0 && seconds <= int64(period/time.Second) {
					resetAt = observedAt.Add(time.Duration(seconds) * time.Second)
				}
			}
			windows = append(windows, sharingWindow{period: period, resetAt: resetAt, usedFraction: sharingUtilization(used) / 100})
		}
	}
	return windows, true
}

func sharingUtilization(raw string) float64 {
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil {
		return math.NaN()
	}
	return value
}

func sharingResetAt(raw string) time.Time {
	if seconds, errSeconds := strconv.ParseInt(raw, 10, 64); errSeconds == nil && seconds >= 0 {
		return time.Unix(seconds, 0)
	}
	resetAt, _ := time.Parse(time.RFC3339, raw)
	return resetAt
}
