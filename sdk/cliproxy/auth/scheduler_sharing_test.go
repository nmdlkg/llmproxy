package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPluginSchedulerReceivesSharingMetadata(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		manager.RegisterExecutor(schedulerTestExecutor{provider: "gemini"})
		_, errRegister := manager.Register(context.Background(), &Auth{
			ID: "owned", Provider: "gemini",
			Metadata: map[string]any{"owner_user_id": "user-1", "shared": false, "access_token": "secret", "nested": map[string]any{"token": "secret"}},
		})
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		calls := 0
		manager.SetPluginScheduler(&fakePluginScheduler{pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			calls++
			if len(req.Candidates) != 1 {
				t.Fatalf("candidates = %d", len(req.Candidates))
			}
			metadata := req.Candidates[0].Metadata
			if len(metadata) != 3 || metadata["shared"] != false || metadata["owner_user_id"] != "user-1" || metadata["owned_by_requester"] != true {
				t.Fatal("sharing metadata missing or non-allowlisted metadata exposed")
			}
			metadata["shared"] = true
			return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
		}})
		ctx := constant.WithTenant(context.Background(), "user-1", "")
		var selected *Auth
		var errPick error
		if mixed {
			selected, _, _, errPick = manager.pickNextMixed(ctx, []string{"gemini", "claude"}, "", cliproxyexecutor.Options{}, nil)
		} else {
			selected, _, errPick = manager.pickNext(ctx, "gemini", "", cliproxyexecutor.Options{}, nil)
		}
		if errPick != nil || selected == nil || selected.ID != "owned" || calls != 1 {
			t.Fatalf("fallback failed: calls=%d, err=%v", calls, errPick)
		}
		stored, _ := manager.GetByID("owned")
		if stored.Metadata["shared"] != false {
			t.Fatal("plugin mutated stored sharing flag")
		}
	}
}

func TestSchedulerCandidateMetadataAccountIdentity(t *testing.T) {
	first := schedulerCandidateMetadata(&Auth{Provider: "codex", Metadata: map[string]any{"account_id": "acct-1", "email": "same@example.com", "access_token": "secret-a"}})
	duplicate := schedulerCandidateMetadata(&Auth{Provider: "Codex", Attributes: map[string]string{"account_id": "acct-1", "email": "SAME@example.com"}, Metadata: map[string]any{"access_token": "secret-b"}})
	other := schedulerCandidateMetadata(&Auth{Provider: "codex", Metadata: map[string]any{"account_id": "acct-2"}})
	seatA := schedulerCandidateMetadata(&Auth{Provider: "codex", Metadata: map[string]any{"account_id": "workspace-1", "email": "alice@example.com"}})
	seatB := schedulerCandidateMetadata(&Auth{Provider: "codex", Metadata: map[string]any{"account_id": "workspace-1", "email": "bob@example.com"}})
	identity, _ := first["account_identity"].(string)
	if identity == "" || identity != duplicate["account_identity"] || identity == other["account_identity"] {
		t.Fatalf("identities: first=%v duplicate=%v other=%v", first, duplicate, other)
	}
	if seatA["account_identity"] == seatB["account_identity"] {
		t.Fatalf("different seats in one workspace must have different identities: seatA=%v seatB=%v", seatA, seatB)
	}
	for _, rawValue := range []string{"acct-1", "workspace-1", "alice@example.com", "bob@example.com"} {
		if strings.Contains(identity, rawValue) || strings.Contains(seatA["account_identity"].(string), rawValue) || strings.Contains(seatB["account_identity"].(string), rawValue) {
			t.Fatalf("identity must not contain raw value %q: first=%v seatA=%v seatB=%v", rawValue, first, seatA, seatB)
		}
	}
	if len(first) != 1 || len(seatA) != 1 || len(seatB) != 1 {
		t.Fatalf("identity must be the only exposed field: first=%v seatA=%v seatB=%v", first, seatA, seatB)
	}
	if tokenOnly := schedulerCandidateMetadata(&Auth{Provider: "codex", Metadata: map[string]any{"access_token": "secret"}}); tokenOnly != nil {
		t.Fatalf("token-derived identity must not be exposed: %v", tokenOnly)
	}
}

func TestOwnedCredentialSharingInLocalSchedulers(t *testing.T) {
	for _, mode := range []string{"builtin", "plugin fallback"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			m.RegisterExecutor(schedulerTestExecutor{provider: "gemini"})
			if mode == "plugin fallback" {
				m.SetPluginScheduler(&fakePluginScheduler{pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					if len(req.Candidates) != 1 {
						t.Fatalf("scheduler received %d eligible credentials, want one", len(req.Candidates))
					}
					return pluginapi.SchedulerPickResponse{}, false, nil
				}})
			}

			const ownedID = "ax69-owned"
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(ownedID, "claude", []*registry.ModelInfo{{ID: "ax69-first"}, {ID: "ax69-second"}})
			t.Cleanup(func() { reg.UnregisterClient(ownedID) })
			ctxOwner := constant.WithTenant(context.Background(), "owner", "")
			ctxOther := constant.WithTenant(context.Background(), "other", "")
			now := time.Now()
			reset := now.Add(weeklySharingPeriod).Format(time.RFC3339)
			headers := http.Header{}
			headers.Set("anthropic-ratelimit-unified-7d-reset", reset)
			headers.Set("anthropic-ratelimit-unified-7d-utilization", ".25")
			record := &Auth{ID: ownedID, Provider: "claude", Metadata: map[string]any{"owner_user_id": "owner", "shared": false, ShareCapPercentMetadataKey: 50}}
			record.Quota.ObserveResponseHeadersForProvider(record.Provider, headers, now)
			if _, errRegister := m.Register(ctxOwner, record); errRegister != nil {
				t.Fatal(errRegister)
			}
			opts := cliproxyexecutor.Options{}
			if picked, _, _, errPick := m.pickNextMixed(ctxOwner, []string{"claude", "gemini"}, "ax69-first", opts, nil); errPick != nil || picked.ID != ownedID {
				t.Fatalf("owner could not select their private credential: %v", errPick)
			}
			if picked, _, errPick := m.pickNext(ctxOther, "claude", "ax69-first", opts, nil); errPick == nil || picked != nil {
				t.Fatal("private credential was eligible for a different tenant")
			}

			record.Metadata["shared"] = true
			record.Quota = QuotaState{}
			if _, errUpdate := m.Update(ctxOwner, record); errUpdate != nil {
				t.Fatal(errUpdate)
			}
			if picked, _, errPick := m.pickNext(ctxOther, "claude", "ax69-first", opts, nil); errPick != nil || picked.ID != ownedID {
				t.Fatalf("credential with shareable quota: %v", errPick)
			}

			headers.Set("anthropic-ratelimit-unified-7d-utilization", ".9")
			resultCtx := logging.WithResponseHeadersHolder(ctxOwner)
			logging.SetResponseHeaders(resultCtx, headers)
			m.MarkResult(resultCtx, Result{AuthID: ownedID, Provider: record.Provider, Model: "ax69-second", Success: true})
			if picked, _, errPick := m.pickNext(ctxOther, "claude", "ax69-first", opts, nil); errPick == nil || picked != nil {
				t.Fatal("credential below the owner reserve was eligible for a different tenant")
			}
		})
	}
}

func TestCredentialOwnerReserveDeclinesUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, period := range []time.Duration{weeklySharingPeriod, shortSharingPeriod} {
		for _, cap := range []ShareCapPercent{50, 75, 100} {
			t.Run(period.String()+"/"+strconv.Itoa(int(cap)), func(t *testing.T) {
				window := sharingWindow{period: period, resetAt: now.Add(period), usedFraction: float64(cap) / 100}
				if window.hasSurplus(cap, now) {
					t.Fatal("shared at the opening boundary")
				}
				window.usedFraction -= .01
				if !window.hasSurplus(cap, now) {
					t.Fatal("surplus below the opening boundary was unavailable")
				}
				window.usedFraction = (1 + float64(cap)/100) / 2
				if window.hasSurplus(cap, now.Add(period/2)) {
					t.Fatal("shared at the halfway boundary")
				}
				window.usedFraction -= .01
				if !window.hasSurplus(cap, now.Add(period/2)) {
					t.Fatal("surplus below the halfway boundary was unavailable")
				}
				if window.hasSurplus(cap, window.resetAt) {
					t.Fatal("used an observation from the previous window")
				}
			})
		}
	}
}

func TestClaudeSharingRequiresCurrentQuota(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	auth := &Auth{Provider: "claude", Metadata: map[string]any{"owner_user_id": "owner", "shared": true, ShareCapPercentMetadataKey: 50}}
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-7d-utilization", ".6")
	headers.Set("anthropic-ratelimit-unified-7d-reset", now.Add(weeklySharingPeriod/2).Format(time.RFC3339))
	headers.Set("anthropic-ratelimit-unified-5h-utilization", ".6")
	headers.Set("anthropic-ratelimit-unified-5h-reset", now.Add(shortSharingPeriod).Format(time.RFC3339))
	auth.Quota.ObserveResponseHeadersForProvider(auth.Provider, headers, now)
	if auth.allowsSharing("other", now) {
		t.Fatal("weekly surplus overrode the short window reserve")
	}
	headers.Set("anthropic-ratelimit-unified-5h-reset", now.Add(shortSharingPeriod/2).Format(time.RFC3339))
	auth.Quota.ObserveResponseHeadersForProvider(auth.Provider, headers, now)
	if !auth.allowsSharing("other", now) {
		t.Fatal("both windows have surplus")
	}
	if auth.allowsSharing("other", now.Add(sharingObservationMaxAge+time.Second)) {
		t.Fatal("accepted stale quota")
	}
	headers.Del("anthropic-ratelimit-unified-7d-utilization")
	auth.Quota.ObserveResponseHeadersForProvider(auth.Provider, headers, now)
	if auth.allowsSharing("other", now) {
		t.Fatal("accepted unknown weekly quota")
	}
}

func TestCodexSharingAfterReset(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	auth := &Auth{Provider: "codex", Metadata: map[string]any{"owner_user_id": "owner", "shared": true}}
	headers := http.Header{}
	headers.Set("x-codex-primary-window-minutes", "10080")
	headers.Set("x-codex-primary-used-percent", "90")
	headers.Set("x-codex-primary-reset-after-seconds", "30")
	headers.Set("x-codex-secondary-window-minutes", "300")
	headers.Set("x-codex-secondary-used-percent", "100")
	headers.Set("x-codex-secondary-reset-after-seconds", "30")
	auth.Quota.ObserveResponseHeadersForProvider(auth.Provider, headers, now)
	if auth.allowsSharing("other", now) {
		t.Fatal("quota exhausted despite the legacy 100% cap")
	}
	now = now.Add(30 * time.Second)
	if auth.allowsSharing("other", now) {
		t.Fatal("assumed reset without observing a new window")
	}
	headers.Set("x-codex-primary-used-percent", "0")
	headers.Set("x-codex-primary-reset-after-seconds", "604800")
	headers.Set("x-codex-secondary-used-percent", "0")
	headers.Set("x-codex-secondary-reset-after-seconds", "18000")
	auth.Quota.ObserveResponseHeadersForProvider(auth.Provider, headers, now)
	if !auth.allowsSharing("other", now) {
		t.Fatal("new windows have fresh quota")
	}
}

func TestLocalCreditsPoolKeepsOwnedCredentialsPrivate(t *testing.T) {
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})
	owner := constant.WithTenant(context.Background(), "owner", "")
	other := constant.WithTenant(context.Background(), "other", "")
	const authID = "ax69-private-antigravity"
	const model = "claude-sonnet-4-6"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	if _, errRegister := m.Register(owner, &Auth{ID: authID, Provider: "antigravity", Metadata: map[string]any{"owner_user_id": "owner", "shared": false}}); errRegister != nil {
		t.Fatal(errRegister)
	}
	opts := cliproxyexecutor.Options{}
	ownedPool, errOwner := m.findAllAntigravityCreditsCandidateAuths(owner, model, opts)
	if errOwner != nil || len(ownedPool) != 1 || ownedPool[0].auth.ID != authID {
		t.Fatalf("owner's credit pool: %v, %v", ownedPool, errOwner)
	}
	otherPool, errOther := m.findAllAntigravityCreditsCandidateAuths(other, model, opts)
	if errOther != nil || len(otherPool) != 0 {
		t.Fatalf("other tenant's credit pool: %v, %v", otherPool, errOther)
	}
}
