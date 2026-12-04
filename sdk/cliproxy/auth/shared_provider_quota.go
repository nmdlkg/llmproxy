package auth

import (
	"math"
	"strings"
	"time"
)

const (
	sharedQuotaRefreshInterval = 20 * time.Minute
	sharedQuotaResetLead       = 30 * time.Second
	sharedQuotaIncompleteDelay = time.Minute
)

// SharedQuotaWindow describes an account-wide quota window read from a provider.
type SharedQuotaWindow struct {
	Period      time.Duration
	ResetAt     time.Time
	UsedPercent float64
}

type sharedProviderQuota struct {
	observedAt      time.Time
	weekly          sharingWindow
	short           sharingWindow
	shortObservedAt time.Time
}

func (q *sharedProviderQuota) refreshAt() time.Time {
	if q == nil {
		return time.Time{}
	}
	if !q.weekly.isCurrent(q.observedAt) || (q.short.period != 0 &&
		(!q.shortObservedAt.Equal(q.observedAt) || !q.short.isCurrent(q.observedAt))) {
		return q.observedAt.Add(sharedQuotaIncompleteDelay)
	}
	next := q.observedAt.Add(sharedQuotaRefreshInterval)
	for _, window := range []sharingWindow{q.weekly, q.short} {
		if window.period == 0 {
			continue
		}
		due := window.resetAt.Add(-sharedQuotaResetLead)
		if !q.observedAt.Before(due) {
			due = window.resetAt.Add(time.Second)
		}
		if due.Before(next) {
			next = due
		}
	}
	return next
}

func (a *Auth) canProbeSharedProviderQuota() bool {
	if a == nil || a.Disabled || a.Status == StatusDisabled || a.OwnerUserID() == "" ||
		!a.Shared() || !a.ShareCapPercent().Valid() || a.AuthKind() != AuthKindOAuth || IsPluginVirtualAuth(a) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(a.Provider)) {
	case "claude", "codex":
		return a.OAuthAccessToken() != ""
	default:
		return false
	}
}

func sameSharedQuotaCredentials(a, b *Auth) bool {
	left, right := a.canProbeSharedProviderQuota(), b.canProbeSharedProviderQuota()
	if !left || !right {
		return left == right
	}
	return strings.EqualFold(strings.TrimSpace(a.Provider), strings.TrimSpace(b.Provider)) &&
		a.OwnerUserID() == b.OwnerUserID() && a.ProxyURL == b.ProxyURL &&
		authMetadataString(a, "account_id") == authMetadataString(b, "account_id") &&
		a.OAuthAccessToken() == b.OAuthAccessToken() && !CredentialsChanged(a, b)
}

// SharedProviderQuotaTarget is a snapshot of an eligible local credential and
// the next time its provider observation should be refreshed.
type SharedProviderQuotaTarget struct {
	Credential *Auth
	Revision   uint64
	RefreshAt  time.Time
}

// SharedProviderQuotaTargets lists only enabled, user-owned shared OAuth credentials.
func (m *Manager) SharedProviderQuotaTargets() []SharedProviderQuotaTarget {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var targets []SharedProviderQuotaTarget
	for _, a := range m.auths {
		if a.canProbeSharedProviderQuota() {
			targets = append(targets, SharedProviderQuotaTarget{
				Credential: a.Clone(),
				Revision:   a.sharedQuotaRevision,
				RefreshAt:  a.sharedProviderQuota.refreshAt(),
			})
		}
	}
	return targets
}

func (a *Auth) matchesSharedQuotaProbe(probe *Auth) bool {
	return probe != nil && a.canProbeSharedProviderQuota() &&
		a.RegistrationEpoch == probe.RegistrationEpoch && a.sharedQuotaRevision == probe.sharedQuotaRevision &&
		sameSharedQuotaCredentials(a, probe)
}

// SharedProviderQuotaProbeCurrent reports whether a pending probe still targets
// the current eligible credential.
func (m *Manager) SharedProviderQuotaProbeCurrent(probe *Auth) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return probe != nil && m.auths[probe.ID].matchesSharedQuotaProbe(probe)
}

// ObserveSharedProviderQuota installs a normalized account-wide observation
// without mutating live cooldown state or passive response headers.
func (m *Manager) ObserveSharedProviderQuota(credential *Auth, observedAt time.Time, windows []SharedQuotaWindow) bool {
	if credential == nil || !currentSharingObservation(observedAt, time.Now()) {
		return false
	}
	next := &sharedProviderQuota{observedAt: observedAt}
	for _, window := range windows {
		var dst *sharingWindow
		switch window.Period {
		case weeklySharingPeriod:
			dst = &next.weekly
		case shortSharingPeriod:
			dst = &next.short
		default:
			continue
		}
		if dst.period != 0 {
			// Two purported windows of the same period are ambiguous.
			dst.usedFraction = math.NaN()
			continue
		}
		*dst = sharingWindow{period: window.Period, resetAt: window.ResetAt, usedFraction: window.UsedPercent / 100}
	}
	m.mu.Lock()
	current := m.auths[credential.ID]
	if !current.matchesSharedQuotaProbe(credential) ||
		(current.sharedProviderQuota != nil && !current.sharedProviderQuota.observedAt.Before(observedAt)) {
		m.mu.Unlock()
		return false
	}
	if next.short.period != 0 {
		next.shortObservedAt = observedAt
	} else if previous := current.sharedProviderQuota; previous != nil {
		next.short, next.shortObservedAt = previous.short, previous.shortObservedAt
	}
	current.sharedProviderQuota = next
	current.Generation++
	snapshot := current.Clone()
	m.mu.Unlock()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	return true
}
