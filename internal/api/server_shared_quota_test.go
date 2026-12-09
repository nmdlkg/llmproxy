package api

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/providerquota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSharedQuotaSupervisorStartupResetAndLateCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
		registerSharedQuotaProbeFixture(t, manager, "shared", "owner", true)
		registerSharedQuotaProbeFixture(t, manager, "private", "owner", false)
		registerSharedQuotaProbeFixture(t, manager, "ownerless", "", true)
		disabled := registerSharedQuotaProbeFixture(t, manager, "disabled", "owner", true)
		disabled.Disabled = true
		if _, err := manager.Update(context.Background(), disabled); err != nil {
			t.Fatal(err)
		}

		cfg := &config.Config{}
		cfg.Tenancy.Enabled = true
		supervisor := newSharedQuotaSupervisor(manager, cfg)
		var calls atomic.Int32
		shortReset := time.Now().Add(45 * time.Second)
		supervisor.fetch = func(_ context.Context, _ *config.Config, cred *auth.Auth) ([]providerquota.Window, error) {
			if cred.ID != "shared" && cred.ID != "added" {
				t.Errorf("unexpected quota probe for %s", cred.ID)
			}
			calls.Add(1)
			return sharedQuotaProbeFixtureWindows(shortReset), nil
		}
		runtime := &forkRuntime{sharedQuotaSupervisor: supervisor}
		stop := runtime.start(context.Background())
		defer stop()
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("startup probes = %d, want 1", got)
		}
		stored, _ := manager.GetByID("shared")
		if !stored.AllowsRequestSharing(constant.WithTenant(context.Background(), "borrower", "")) {
			t.Fatal("startup probe did not make the shared credential eligible")
		}

		<-time.After(21 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("probes before reset = %d, want 2", got)
		}
		registerSharedQuotaProbeFixture(t, manager, "added", "owner", true)
		<-time.After(10 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 3 {
			t.Fatalf("probes after new credential = %d, want 3", got)
		}
		<-time.After(20 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 5 {
			t.Fatalf("probes after reset = %d, want 5", got)
		}
	})
}

func TestSharedQuotaSupervisorBoundsProbesAndDiscardsCanceledResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
		for i := range sharedQuotaParallel + 2 {
			registerSharedQuotaProbeFixture(t, manager, fmt.Sprint(i), "owner", true)
		}
		cfg := &config.Config{}
		cfg.Tenancy.Enabled = true
		supervisor := newSharedQuotaSupervisor(manager, cfg)
		var calls, canceled atomic.Int32
		supervisor.fetch = func(ctx context.Context, _ *config.Config, _ *auth.Auth) ([]providerquota.Window, error) {
			calls.Add(1)
			<-ctx.Done()
			canceled.Add(1)
			return sharedQuotaProbeFixtureWindows(time.Now().Add(time.Hour)), nil
		}
		supervisor.start(context.Background())
		defer supervisor.stop()
		synctest.Wait()
		if got := calls.Load(); got != sharedQuotaParallel {
			t.Fatalf("concurrent probes = %d, want %d", got, sharedQuotaParallel)
		}
		disabled := *cfg
		disabled.Tenancy.Enabled = false
		supervisor.setConfig(&disabled)
		synctest.Wait()
		if got := canceled.Load(); got != sharedQuotaParallel || calls.Load() != sharedQuotaParallel {
			t.Fatalf("disabled tenancy canceled %d probes and started %d, want %d of each", got, calls.Load(), sharedQuotaParallel)
		}
		for _, target := range manager.SharedProviderQuotaTargets() {
			if !target.RefreshAt.IsZero() {
				t.Fatal("canceled probe installed an observation")
			}
		}
	})
}

func TestSharedQuotaSupervisorRetriesFailedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
		registerSharedQuotaProbeFixture(t, manager, "shared", "owner", true)
		cfg := &config.Config{}
		cfg.Tenancy.Enabled = true
		supervisor := newSharedQuotaSupervisor(manager, cfg)
		var calls atomic.Int32
		supervisor.fetch = func(_ context.Context, _ *config.Config, _ *auth.Auth) ([]providerquota.Window, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("synthetic provider failure")
			}
			return sharedQuotaProbeFixtureWindows(time.Now().Add(time.Hour)), nil
		}
		supervisor.start(context.Background())
		defer supervisor.stop()
		synctest.Wait()
		<-time.After(sharedQuotaRetryMin - time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("probe retry ran before backoff, calls=%d", got)
		}
		<-time.After(time.Second + sharedQuotaPollInterval)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("probe retry did not run after backoff, calls=%d", got)
		}
	})
}

func TestSharedQuotaSupervisorDemandSharesProbeAndRespectsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
		cfg := &config.Config{}
		cfg.Tenancy.Enabled = true
		supervisor := newSharedQuotaSupervisor(manager, cfg)
		supervisor.poll = time.Hour
		var calls atomic.Int32
		finish := make(chan struct{})
		supervisor.fetch = func(context.Context, *config.Config, *auth.Auth) ([]providerquota.Window, error) {
			if calls.Add(1) == 1 {
				<-finish
				return nil, errors.New("synthetic provider failure")
			}
			return sharedQuotaProbeFixtureWindows(time.Now().Add(time.Hour)), nil
		}
		ctx := constant.WithTenant(context.Background(), "borrower", "")
		supervisor.start(ctx)
		defer supervisor.stop()
		synctest.Wait()
		registerSharedQuotaProbeFixture(t, manager, "shared", "owner", true)
		ids := map[string]struct{}{"shared": {}}
		results := make(chan bool, 2)
		for range cap(results) {
			go func() { results <- supervisor.requestProbe(ctx, ids) }()
		}
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("demand started %d probes, want one", got)
		}
		close(finish)
		for range cap(results) {
			if <-results {
				t.Fatal("failed probe reported an eligible credential")
			}
		}
		if supervisor.requestProbe(ctx, ids) || calls.Load() != 1 {
			t.Fatal("request bypassed the probe backoff")
		}
		<-time.After(sharedQuotaRetryMin)
		if !supervisor.requestProbe(ctx, ids) || calls.Load() != 2 {
			t.Fatal("request did not recover the credential after backoff")
		}
	})
}

func TestSharedQuotaDemandQueuesBeforeRoutineRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
		credential, err := manager.Register(context.Background(), &auth.Auth{
			ID: "claude-share", Provider: "claude",
			Metadata: map[string]any{"owner_user_id": "owner", "shared": true, "access_token": "fixture"},
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		weekly := auth.SharedQuotaWindow{Period: 7 * 24 * time.Hour, ResetAt: now.Add(7 * 24 * time.Hour), UsedPercent: 10}
		short := auth.SharedQuotaWindow{Period: 5 * time.Hour, ResetAt: now.Add(-time.Second), UsedPercent: 99}
		if !manager.ObserveSharedProviderQuota(credential, now, []auth.SharedQuotaWindow{weekly, short}) {
			t.Fatal("could not store previous observation")
		}
		cfg := &config.Config{}
		cfg.Tenancy.Enabled = true
		supervisor := newSharedQuotaSupervisor(manager, cfg)
		supervisor.poll = time.Hour
		var probes atomic.Int32
		supervisor.fetch = func(context.Context, *config.Config, *auth.Auth) ([]providerquota.Window, error) {
			probes.Add(1)
			windows := sharedQuotaProbeFixtureWindows(time.Now().Add(time.Hour))
			zero := 0.0
			windows[0].UsedPercent, windows[0].ResetAt, windows[0].Inactive = &zero, nil, true
			return windows, nil
		}
		borrower := constant.WithTenant(context.Background(), "borrower", "")
		supervisor.start(borrower)
		defer supervisor.stop()
		synctest.Wait()
		if probes.Load() != 0 {
			t.Fatal("background refresh ran before its scheduled time")
		}
		<-time.After(time.Second)
		if !supervisor.requestProbe(borrower, map[string]struct{}{credential.ID: {}}) || probes.Load() != 1 {
			t.Fatal("request-triggered quota refresh did not restore the shared credential")
		}
	})
}

func registerSharedQuotaProbeFixture(t *testing.T, manager *auth.Manager, id, owner string, shared bool) *auth.Auth {
	t.Helper()
	registered, err := manager.Register(context.Background(), &auth.Auth{
		ID: id, Provider: "codex",
		Metadata: map[string]any{"owner_user_id": owner, "shared": shared, "access_token": "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return registered
}

func sharedQuotaProbeFixtureWindows(shortReset time.Time) []providerquota.Window {
	used := 10.0
	weeklyReset := time.Now().Add(7 * 24 * time.Hour)
	return []providerquota.Window{
		{WindowSeconds: 5 * 60 * 60, UsedPercent: &used, ResetAt: &shortReset},
		{WindowSeconds: 7 * 24 * 60 * 60, UsedPercent: &used, ResetAt: &weeklyReset},
	}
}
