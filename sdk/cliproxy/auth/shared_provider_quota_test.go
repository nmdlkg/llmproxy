package auth

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSharedProviderQuotaWarmsBothSchedulers(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, plugin := range []bool{false, true} {
			mode := "builtin"
			if plugin {
				mode = "plugin"
			}
			t.Run(provider+"/"+mode, func(t *testing.T) {
				ctx := constant.WithTenant(context.Background(), "requester", "")
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				manager.RegisterExecutor(schedulerTestExecutor{provider: provider})
				const model = "shared-quota-startup"
				for _, id := range []string{"mine", "shared"} {
					registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				}
				own := &Auth{ID: "mine", Provider: provider, Metadata: map[string]any{"owner_user_id": "requester"}}
				if _, err := manager.Register(ctx, own); err != nil {
					t.Fatal(err)
				}
				shared := registerSharedQuotaAuth(t, manager, provider)
				want := 1
				if plugin {
					manager.SetPluginScheduler(&fakePluginScheduler{pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
						if len(req.Candidates) != want {
							t.Fatalf("received %d eligible credentials, want %d", len(req.Candidates), want)
						}
						return pluginapi.SchedulerPickResponse{}, false, nil
					}})
				}
				if _, _, err := manager.pickNext(ctx, provider, model, cliproxyexecutor.Options{}, nil); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				windows := knownSharedQuotaWindows(now)
				if !manager.ObserveSharedProviderQuota(shared, now, windows) {
					t.Fatal("rejected live provider observation")
				}
				want = 2
				if _, _, err := manager.pickNext(ctx, provider, model, cliproxyexecutor.Options{}, nil); err != nil {
					t.Fatal(err)
				}
				if plugin {
					manager.SetPluginScheduler(nil)
				}
				pick, _, err := manager.pickNext(ctx, provider, model, cliproxyexecutor.Options{}, map[string]struct{}{"mine": {}})
				if err != nil || pick.ID != shared.ID {
					t.Fatalf("fallback could not select warmed shared credential: %v", err)
				}
			})
		}
	}
}

func TestSharedProviderQuotaFreshnessAcrossPartialResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		shared := registerSharedQuotaAuth(t, manager, "claude")
		now := time.Now()
		windows := knownSharedQuotaWindows(now)
		check := func(want bool) {
			t.Helper()
			stored, _ := manager.GetByID(shared.ID)
			if got := stored.allowsSharing("other", time.Now()); got != want {
				t.Fatalf("sharing eligible = %v, want %v", got, want)
			}
			if !stored.allowsSharing("owner", time.Now()) {
				t.Fatal("owner lost access to their credential")
			}
		}
		activeAt := now.Add(-2 * time.Second)
		if !manager.ObserveSharedProviderQuota(shared, activeAt, windows[1:]) {
			t.Fatal("rejected partial account observation")
		}
		check(false)
		activeAt = now.Add(-time.Second)
		if !manager.ObserveSharedProviderQuota(shared, activeAt, windows) {
			t.Fatal("rejected account observation")
		}
		check(true)

		observe := func(header http.Header) {
			ctx := logging.WithResponseHeadersHolder(context.Background())
			logging.SetResponseHeaders(ctx, header)
			manager.MarkResult(ctx, Result{AuthID: shared.ID, Provider: shared.Provider, Success: true})
		}
		short := http.Header{}
		short.Set("anthropic-ratelimit-unified-5h-utilization", ".1")
		short.Set("anthropic-ratelimit-unified-5h-reset", now.Add(shortSharingPeriod).Format(time.RFC3339))
		observe(short)
		check(true)
		<-time.After(time.Second)
		weekly := http.Header{}
		weekly.Set("anthropic-ratelimit-unified-7d-utilization", ".9")
		weekly.Set("anthropic-ratelimit-unified-7d-reset", now.Add(weeklySharingPeriod).Format(time.RFC3339))
		observe(weekly)
		check(false)
		<-time.After(time.Second)
		observe(short)
		check(false)

		if manager.ObserveSharedProviderQuota(shared, activeAt.Add(-time.Nanosecond), windows) {
			t.Fatal("overlapping older probe replaced current observation")
		}
		check(false)
		<-time.After(time.Second)
		if !manager.ObserveSharedProviderQuota(shared, time.Now(), windows) {
			t.Fatal("rejected newer provider quota")
		}
		check(true)
		<-time.After(sharingObservationMaxAge + time.Second)
		check(false)

		if !manager.ObserveSharedProviderQuota(shared, time.Now(), windows[1:]) {
			t.Fatal("rejected newer partial account observation")
		}
		check(false)
	})
}

func TestSharedQuotaObservationMaxAgeReload(t *testing.T) {
	for _, passive := range []bool{false, true} {
		name := "background"
		if passive {
			name = "response_headers"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				const provider, model = "claude", "shared-quota-max-age"
				manager.RegisterExecutor(schedulerTestExecutor{provider: provider})
				shared := registerSharedQuotaAuth(t, manager, provider)
				registry.GetGlobalRegistry().RegisterClient(shared.ID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(shared.ID) })
				start := time.Now()
				shortReset := start.Add(time.Hour)
				if passive {
					ctx := logging.WithResponseHeadersHolder(context.Background())
					logging.SetResponseHeaders(ctx, http.Header{
						"Anthropic-Ratelimit-Unified-5h-Utilization": {".1"},
						"Anthropic-Ratelimit-Unified-5h-Reset":       {shortReset.Format(time.RFC3339)},
						"Anthropic-Ratelimit-Unified-7d-Utilization": {".1"},
						"Anthropic-Ratelimit-Unified-7d-Reset":       {start.Add(weeklySharingPeriod).Format(time.RFC3339)},
					})
					manager.MarkResult(ctx, Result{AuthID: shared.ID, Provider: provider, Success: true})
				} else if !manager.ObserveSharedProviderQuota(shared, start, []SharedQuotaWindow{
					{Period: weeklySharingPeriod, ResetAt: start.Add(weeklySharingPeriod), UsedPercent: 10},
					{Period: shortSharingPeriod, ResetAt: shortReset, UsedPercent: 10},
				}) {
					t.Fatal("background observation was rejected")
				}
				ctx := constant.WithTenant(context.Background(), "borrower", "")
				check := func(want bool) {
					t.Helper()
					options := cliproxyexecutor.Options{}
					if _, _, errPick := manager.pickNext(ctx, provider, model, options, nil); (errPick == nil) != want {
						t.Fatalf("native picker eligibility = %v, want %v", errPick, want)
					}
					if _, _, errPick := manager.pickNextLegacy(ctx, provider, model, options, nil); (errPick == nil) != want {
						t.Fatalf("legacy picker eligibility = %v, want %v", errPick, want)
					}
					stored, _ := manager.GetByID(shared.ID)
					if manager.AllowsRequestSharing(ctx, stored) != want {
						t.Fatalf("direct manager eligibility differs from %v", want)
					}
				}
				check(true)
				<-time.After(45 * time.Minute)
				check(false)
				cfg := &internalconfig.Config{Tenancy: internalconfig.TenancyConfig{SharedQuotaObservationMaxAge: "24h"}}
				manager.SetConfig(cfg)
				check(true)
				manager.SetConfig(&internalconfig.Config{})
				check(false)
				manager.SetConfig(cfg)
				<-time.After(15 * time.Minute)
				check(false)
			})
		})
	}
}

func TestSharedQuotaDemandRetriesExhaustedSelection(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	const provider, model = "claude", "shared-quota-demand"
	manager.RegisterExecutor(schedulerTestExecutor{provider: provider})
	shared := registerSharedQuotaAuth(t, manager, provider)
	registry.GetGlobalRegistry().RegisterClient(shared.ID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(shared.ID) })
	manager.SetSharedQuotaProbe(func(_ context.Context, ids map[string]struct{}) bool {
		if _, ok := ids[shared.ID]; !ok || len(ids) != 1 {
			t.Fatalf("probe targets = %v", ids)
		}
		now := time.Now()
		return manager.ObserveSharedProviderQuota(shared, now, knownSharedQuotaWindows(now))
	})
	ctx := constant.WithTenant(context.Background(), "borrower", "")
	selected, _, _, err := manager.pickNextMixedWithLazyDiscovery(ctx, []string{provider}, model, cliproxyexecutor.Options{}, nil)
	if err != nil || selected == nil || selected.ID != shared.ID {
		t.Fatalf("selection after demand = %v, err = %v", selected != nil, err)
	}
}

func TestClaudeSharedQuotaAcceptsExplicitlyIdleShortWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		credential := registerSharedQuotaAuth(t, manager, "claude")
		borrower := constant.WithTenant(context.Background(), "borrower", "")
		start := time.Now()
		windows := knownSharedQuotaWindows(start)
		windows[1].ResetAt = start.Add(time.Minute)
		windows[1].UsedPercent = 100
		if !manager.ObserveSharedProviderQuota(credential, start, windows) {
			t.Fatal("could not store initial observation")
		}
		<-time.After(2 * time.Minute)
		windows[1] = SharedQuotaWindow{Period: shortSharingPeriod}
		if !manager.ObserveSharedProviderQuota(credential, time.Now(), windows) {
			t.Fatal("could not store incomplete observation")
		}
		snapshot, _ := manager.GetByID(credential.ID)
		if manager.AllowsRequestSharing(borrower, snapshot) {
			t.Fatal("missing reset without an explicit idle signal allowed sharing")
		}
		<-time.After(time.Second)
		windows[1].Inactive = true
		if !manager.ObserveSharedProviderQuota(credential, time.Now(), windows) {
			t.Fatal("could not store idle observation")
		}
		snapshot, _ = manager.GetByID(credential.ID)
		if !manager.AllowsRequestSharing(borrower, snapshot) {
			t.Fatal("explicitly idle short window prevented sharing after reset")
		}
		<-time.After(sharingObservationMaxAge + time.Second)
		if manager.AllowsRequestSharing(borrower, snapshot) {
			t.Fatal("expired idle observation still allowed sharing")
		}
	})
}

func TestSharedProviderQuotaRetainsKnownShortWindowAcrossOmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		shared := registerSharedQuotaAuth(t, manager, "claude")
		now := time.Now()
		windows := knownSharedQuotaWindows(now)
		headers := http.Header{}
		headers.Set("anthropic-ratelimit-unified-5h-utilization", ".9")
		headers.Set("anthropic-ratelimit-unified-5h-reset", now.Add(shortSharingPeriod).Format(time.RFC3339))
		ctx := logging.WithResponseHeadersHolder(context.Background())
		logging.SetResponseHeaders(ctx, headers)
		manager.MarkResult(ctx, Result{AuthID: shared.ID, Provider: shared.Provider, Success: true})
		<-time.After(time.Second)
		if !manager.ObserveSharedProviderQuota(shared, time.Now(), windows[:1]) {
			t.Fatal("rejected known weekly quota")
		}
		stored, _ := manager.GetByID(shared.ID)
		if stored.allowsSharing("other", time.Now()) {
			t.Fatal("weekly-only observation cleared the known short reserve")
		}
		<-time.After(time.Second)
		if !manager.ObserveSharedProviderQuota(shared, time.Now(), windows) {
			t.Fatal("rejected newer provider quota")
		}
		stored, _ = manager.GetByID(shared.ID)
		if !stored.allowsSharing("other", time.Now()) {
			t.Fatal("new known short quota did not restore sharing")
		}
		<-time.After(sharingObservationMaxAge + time.Second)
		if !manager.ObserveSharedProviderQuota(shared, time.Now(), windows[:1]) {
			t.Fatal("rejected newer weekly quota")
		}
		stored, _ = manager.GetByID(shared.ID)
		if stored.allowsSharing("other", time.Now()) {
			t.Fatal("weekly-only observation made stale short quota fresh")
		}
		if got, want := manager.SharedProviderQuotaTargets()[0].RefreshAt, time.Now().Add(sharedQuotaIncompleteDelay); !got.Equal(want) {
			t.Fatalf("retained short quota refresh due at %v, want %v", got, want)
		}
	})
}

func TestSharedProviderQuotaRejectsDuplicateCodexWindows(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	shared := registerSharedQuotaAuth(t, manager, "codex")
	now := time.Now()
	windows := knownSharedQuotaWindows(now)
	if !manager.ObserveSharedProviderQuota(shared, now.Add(-time.Second), windows) {
		t.Fatal("rejected provider quota")
	}
	headers := http.Header{}
	for prefix, used := range map[string]string{"X-Codex-Primary-": "90", "X-Codex-Secondary-": "10"} {
		headers.Set(prefix+"Window-Minutes", "10080")
		headers.Set(prefix+"Used-Percent", used)
		headers.Set(prefix+"Reset-At", now.Add(weeklySharingPeriod).Format(time.RFC3339))
	}
	ctx := logging.WithResponseHeadersHolder(context.Background())
	logging.SetResponseHeaders(ctx, headers)
	manager.MarkResult(ctx, Result{AuthID: shared.ID, Provider: shared.Provider, Success: true})
	stored, _ := manager.GetByID(shared.ID)
	if stored.allowsSharing("other", time.Now()) {
		t.Fatal("duplicate Codex windows discarded the more restrictive reading")
	}
}

func TestSharedProviderQuotaRejectsReplacedCredentialAndPreservesCooldown(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	shared := registerSharedQuotaAuth(t, manager, "claude")
	old := shared.Clone()
	shared.Metadata["access_token"] = "replacement"
	shared.Quota.Reason = "credential_quota"
	shared.Quota.Exceeded = true
	shared.Quota.NextRecoverAt = time.Now().Add(time.Minute)
	shared, err := manager.Update(context.Background(), shared)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	windows := knownSharedQuotaWindows(now)
	if manager.ObserveSharedProviderQuota(old, now, windows) {
		t.Fatal("probe survived a token replacement")
	}
	if !manager.ObserveSharedProviderQuota(shared, now, windows) {
		t.Fatal("fresh credential did not accept observation")
	}
	stored, _ := manager.GetByID(shared.ID)
	if stored.Quota.Reason != shared.Quota.Reason || stored.Quota.Exceeded != shared.Quota.Exceeded ||
		!stored.Quota.NextRecoverAt.Equal(shared.Quota.NextRecoverAt) {
		t.Fatal("active provider observation modified live cooldown")
	}
	beforeToggle := shared.Clone()
	shared.Metadata["shared"] = false
	if _, err := manager.Update(context.Background(), shared); err != nil {
		t.Fatal(err)
	}
	shared.Metadata["shared"] = true
	if _, err := manager.Update(context.Background(), shared); err != nil {
		t.Fatal(err)
	}
	if manager.ObserveSharedProviderQuota(beforeToggle, time.Now(), windows) {
		t.Fatal("probe survived turning sharing off and on")
	}
	stored, _ = manager.GetByID(shared.ID)
	if stored.allowsSharing("other", time.Now()) {
		t.Fatal("re-enabled credential re-used an old account observation")
	}
}

func registerSharedQuotaAuth(t *testing.T, manager *Manager, provider string) *Auth {
	t.Helper()
	shared, err := manager.Register(context.Background(), &Auth{
		ID: "shared", Provider: provider,
		Metadata: map[string]any{"owner_user_id": "owner", "shared": true, "access_token": "fixture", ShareCapPercentMetadataKey: 50},
	})
	if err != nil {
		t.Fatal(err)
	}
	return shared
}

func knownSharedQuotaWindows(now time.Time) []SharedQuotaWindow {
	return []SharedQuotaWindow{
		{Period: weeklySharingPeriod, ResetAt: now.Add(weeklySharingPeriod), UsedPercent: 10},
		{Period: shortSharingPeriod, ResetAt: now.Add(shortSharingPeriod), UsedPercent: 20},
	}
}
