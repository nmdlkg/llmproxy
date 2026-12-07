//go:build cgo && (linux || darwin || freebsd)

package pluginhost

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// TestNativeTenancySchedulerSmoke loads a real custom-plugins/tenancy-scheduler
// build through the host loader and exercises register, pick, usage, quiesce,
// and shutdown. Build the library first and point the variable at it:
//
//	(cd custom-plugins/tenancy-scheduler && go build -buildmode=c-shared -o /tmp/tenancy-scheduler.so .)
//	TENANCY_SCHEDULER_PLUGIN=/tmp/tenancy-scheduler.so go test ./internal/pluginhost -run TestNativeTenancySchedulerSmoke
func TestNativeTenancySchedulerSmoke(t *testing.T) {
	path := os.Getenv("TENANCY_SCHEDULER_PLUGIN")
	if path == "" {
		t.Skip("TENANCY_SCHEDULER_PLUGIN is not set")
	}
	host := New()
	client, errOpen := dynamicLibraryLoader{}.Open(pluginFile{ID: "tenancy-scheduler", Path: path}, host)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer client.Shutdown()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	configYAML := []byte("enabled: true\npriority: 100\nmode: optimizer\nstate-path: " + statePath + "\n")
	plugin, errRegister := registerRPCPlugin(ctx, host, "tenancy-scheduler", client, pluginabi.MethodPluginRegister, configYAML)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	if !validPlugin(plugin) {
		t.Fatalf("native plugin registration rejected by host: metadata = %+v", plugin.Metadata)
	}
	if plugin.Capabilities.Scheduler == nil || plugin.Capabilities.UsagePlugin == nil || plugin.Capabilities.SchedulerAcrossPriorities {
		t.Fatalf("capabilities = %+v", plugin.Capabilities)
	}

	host.RegisterPluginForTest("tenancy-scheduler", plugin)

	headers := http.Header{}
	headers.Set("x-codex-primary-used-percent", "10")
	headers.Set("x-codex-primary-window-minutes", "300")
	headers.Set("x-codex-primary-reset-after-seconds", "3600")
	headers.Set("x-codex-secondary-used-percent", "100")
	headers.Set("x-codex-secondary-window-minutes", "10080")
	headers.Set("x-codex-secondary-reset-after-seconds", "300000")
	request := pluginapi.SchedulerPickRequest{Provider: "codex", Model: "gpt-5", Candidates: []pluginapi.SchedulerAuthCandidate{
		{ID: "exhausted", Provider: "codex"},
		{ID: "fresh", Provider: "codex"},
	}}
	if _, errPick := plugin.Capabilities.Scheduler.Pick(ctx, request); errPick != nil {
		t.Fatal(errPick)
	}
	if errUsage := host.HandleUsage(ctx, pluginapi.UsageRecord{
		AuthID: "exhausted", Provider: "codex", Model: "gpt-5", Generate: true, RequestedAt: time.Now(), ResponseHeaders: headers,
	}); errUsage != nil {
		t.Fatal(errUsage)
	}
	for i := 0; i < 3; i++ {
		response, errPick := plugin.Capabilities.Scheduler.Pick(ctx, request)
		if errPick != nil || !response.Handled || response.AuthID != "fresh" {
			t.Fatalf("pick = %+v, err = %v", response, errPick)
		}
	}
	t.Run("shared quota failover", func(t *testing.T) { testNativeSharedQuotaFailover(t, plugin.Capabilities.Scheduler) })
	if _, errQuiesce := callPlugin[rpcEmptyResponse](ctx, client, pluginabi.MethodPluginQuiesce, rpcEmptyResponse{}); errQuiesce != nil {
		t.Fatal(errQuiesce)
	}
	if _, errStat := os.Stat(statePath); errStat != nil {
		t.Fatalf("quiesce did not checkpoint state: %v", errStat)
	}
}

type recordingNativeScheduler struct {
	scheduler  pluginapi.Scheduler
	candidates [][]string
}

func (s *recordingNativeScheduler) PickAuth(ctx context.Context, request pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	var offered []string
	for _, candidate := range request.Candidates {
		offered = append(offered, candidate.ID)
	}
	s.candidates = append(s.candidates, offered)
	result, errPick := s.scheduler.Pick(ctx, request)
	return result, result.Handled, errPick
}

type sharedQuotaFailoverExecutor struct {
	stubCompatExecutor
	attempts []string
}

func (e *sharedQuotaFailoverExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.attempts = append(e.attempts, auth.ID)
	if len(e.attempts) == 1 {
		return coreexecutor.Response{}, &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "fixture provider rate limit"}
	}
	return coreexecutor.Response{Payload: []byte("served by " + auth.ID)}, nil
}

func testNativeSharedQuotaFailover(t *testing.T, pluginScheduler pluginapi.Scheduler) {
	ctx := constant.WithTenant(context.Background(), "comparison-user", "")
	const model = "shared-quota-claude-fixture"
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	executor := &sharedQuotaFailoverExecutor{stubCompatExecutor: stubCompatExecutor{id: "claude"}}
	manager.RegisterExecutor(executor)
	manager.SetRetryConfig(0, 0, 0)
	scheduler := &recordingNativeScheduler{scheduler: pluginScheduler}
	manager.SetPluginScheduler(scheduler)

	var credentials []*coreauth.Auth
	for _, id := range []string{"first-shared-account", "second-shared-account"} {
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		record, errRegister := manager.Register(ctx, &coreauth.Auth{
			ID: id, Provider: "claude",
			Metadata: map[string]any{"owner_user_id": "owner-user", "shared": true, "access_token": "synthetic-" + id},
		})
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		credentials = append(credentials, record)
	}

	request := coreexecutor.Request{Model: model}
	opts := coreexecutor.Options{}
	if _, errExecute := manager.Execute(ctx, []string{"claude"}, request, opts); errExecute == nil || len(executor.attempts) != 0 {
		t.Fatalf("cold shared pool reached upstream: attempts %v, err %v", executor.attempts, errExecute)
	}

	now := time.Now()
	windows := []coreauth.SharedQuotaWindow{
		{Period: 7 * 24 * time.Hour, ResetAt: now.Add(6 * 24 * time.Hour), UsedPercent: 5},
		{Period: 5 * time.Hour, ResetAt: now.Add(4 * time.Hour), UsedPercent: 5},
	}
	for _, record := range credentials {
		if !manager.ObserveSharedProviderQuota(record, now, windows) {
			t.Fatalf("fresh active observation rejected for %s", record.ID)
		}
	}
	response, errExecute := manager.Execute(ctx, []string{"claude"}, request, opts)
	if errExecute != nil || len(executor.attempts) != 2 || executor.attempts[0] == executor.attempts[1] {
		t.Fatalf("native scheduler did not fail over: attempts %v, err %v", executor.attempts, errExecute)
	}
	if got, want := string(response.Payload), "served by "+executor.attempts[1]; got != want {
		t.Fatalf("response = %q, want %q", got, want)
	}
	if len(scheduler.candidates) != 2 || len(scheduler.candidates[0]) != 2 ||
		len(scheduler.candidates[1]) != 1 || scheduler.candidates[1][0] != executor.attempts[1] {
		t.Fatalf("offered candidates = %v, want both accounts, then only the fallback", scheduler.candidates)
	}
}
