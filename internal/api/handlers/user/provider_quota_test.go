package user

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/authfiles"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestGetProviderQuotasScopesOwnedCredentialsAndRedactsSecrets(t *testing.T) {
	harness := newUserTestHarness(t, true)
	harness.writeCredential(t, "owner-a.json", "user-a", false)
	harness.writeCredential(t, "owner-b.json", "user-b", false)

	previousFetcher := fetchProviderQuota
	defer func() { fetchProviderQuota = previousFetcher }()
	var seen []string
	fetchProviderQuota = func(_ context.Context, _ *config.Config, auth *coreauth.Auth) ([]providerQuotaWindow, error) {
		seen = append(seen, auth.ID)
		used := float64(12)
		remaining := float64(88)
		return []providerQuotaWindow{{Name: "5h", UsedPercent: &used, RemainingPercent: &remaining}}, nil
	}

	response := harness.request(t, "user-a", http.MethodGet, "/v0/user/provider-quotas", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /provider-quotas = %d, body = %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if strings.Contains(body, "provider-secret-owner-a") || strings.Contains(body, "provider-secret-owner-b") {
		t.Fatalf("provider secret leaked in quota response: %s", body)
	}
	if strings.Contains(body, "owner-b@example.com") || strings.Contains(body, "owner-b.json") {
		t.Fatalf("other user's quota leaked: %s", body)
	}
	if len(seen) != 1 {
		t.Fatalf("fetches = %d, want one owned credential (seen=%v)", len(seen), seen)
	}
	var payload struct {
		SchemaVersion int  `json:"schema_version"`
		Truncated     bool `json:"truncated"`
		Accounts      []struct {
			Label    string `json:"label"`
			Provider string `json:"provider"`
			Windows  []struct {
				Name             string  `json:"name"`
				UsedPercent      float64 `json:"used_percent"`
				RemainingPercent float64 `json:"remaining_percent"`
			} `json:"windows"`
		} `json:"accounts"`
	}
	if errDecode := json.Unmarshal(response.Body.Bytes(), &payload); errDecode != nil {
		t.Fatalf("decode response: %v", errDecode)
	}
	if payload.SchemaVersion != 1 || payload.Truncated || len(payload.Accounts) != 1 {
		t.Fatalf("payload = %#v, want schema 1 with one account", payload)
	}
	if payload.Accounts[0].Label != "owner-a.json@example.com" || payload.Accounts[0].Provider != "claude" {
		t.Fatalf("account identity = %#v", payload.Accounts[0])
	}
	if len(payload.Accounts[0].Windows) != 1 || payload.Accounts[0].Windows[0].RemainingPercent != 88 {
		t.Fatalf("account windows = %#v", payload.Accounts[0].Windows)
	}
}

func TestProviderQuotaFetchSingleflightAndTokenAwareCache(t *testing.T) {
	harness := newUserTestHarness(t, true)
	harness.writeCredential(t, "owner-a.json", "user-a", false)

	previousFetcher := fetchProviderQuota
	defer func() { fetchProviderQuota = previousFetcher }()
	var calls atomic.Int32
	var fetchMu sync.Mutex
	fetchProviderQuota = func(_ context.Context, _ *config.Config, _ *coreauth.Auth) ([]providerQuotaWindow, error) {
		calls.Add(1)
		fetchMu.Lock()
		defer fetchMu.Unlock()
		time.Sleep(20 * time.Millisecond)
		return []providerQuotaWindow{}, nil
	}

	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if accounts, truncated := harness.handler.providerQuotaAccounts(context.Background(), "user-a"); truncated || len(accounts) != 1 {
				t.Errorf("accounts = %d, want 1", len(accounts))
			}
		}()
	}
	workers.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider fetch calls = %d, want one singleflight call", got)
	}
	authA, _ := harness.manager.GetByID("owner-a.json")
	if authA == nil || providerQuotaCacheKey("user-a", authA) == providerQuotaCacheKey("user-b", authA) {
		t.Fatal("provider quota cache key does not include user ownership")
	}
}

func TestProviderQuotaLimitsOwnedCredentials(t *testing.T) {
	harness := newUserTestHarness(t, true)
	harness.handler.quotaFetchSlots = make(chan struct{}, providerQuotaMaxCredentials)
	for index := 0; index < providerQuotaMaxCredentials+1; index++ {
		harness.writeCredential(t, fmt.Sprintf("owner-%02d.json", index), "user-a", false)
	}

	previousFetcher := fetchProviderQuota
	defer func() { fetchProviderQuota = previousFetcher }()
	var calls atomic.Int32
	fetchProviderQuota = func(_ context.Context, _ *config.Config, _ *coreauth.Auth) ([]providerQuotaWindow, error) {
		calls.Add(1)
		return []providerQuotaWindow{}, nil
	}

	response := harness.request(t, "user-a", http.MethodGet, "/v0/user/provider-quotas", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /provider-quotas = %d, body = %s", response.Code, response.Body.String())
	}
	var payload struct {
		Accounts  []providerQuotaAccount `json:"accounts"`
		Truncated bool                   `json:"truncated"`
	}
	if errDecode := json.Unmarshal(response.Body.Bytes(), &payload); errDecode != nil {
		t.Fatalf("decode response: %v", errDecode)
	}
	if !payload.Truncated || len(payload.Accounts) != providerQuotaMaxCredentials {
		t.Fatalf("payload has %d accounts, truncated=%v; want %d and true", len(payload.Accounts), payload.Truncated, providerQuotaMaxCredentials)
	}
	if got := calls.Load(); got != providerQuotaMaxCredentials {
		t.Fatalf("provider fetch calls = %d, want %d", got, providerQuotaMaxCredentials)
	}
}

func TestProviderQuotaSharedFetchBudgetReturnsBusyWithoutWaiting(t *testing.T) {
	harness := newUserTestHarness(t, true)
	harness.writeCredential(t, "owner-a.json", "user-a", false)
	harness.writeCredential(t, "owner-b.json", "user-b", false)
	harness.handler.quotaFetchSlots = make(chan struct{}, 1)

	previousFetcher := fetchProviderQuota
	defer func() { fetchProviderQuota = previousFetcher }()
	started := make(chan struct{})
	release := make(chan struct{})
	fetchProviderQuota = func(_ context.Context, _ *config.Config, auth *coreauth.Auth) ([]providerQuotaWindow, error) {
		if authfiles.OwnerUserID(auth) == "user-a" {
			close(started)
			<-release
		}
		return []providerQuotaWindow{}, nil
	}

	firstDone := make(chan struct{})
	go func() {
		harness.handler.providerQuotaAccounts(context.Background(), "user-a")
		close(firstDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first provider quota fetch did not start")
	}

	accounts, truncated := harness.handler.providerQuotaAccounts(context.Background(), "user-b")
	if truncated || len(accounts) != 1 || accounts[0].Status != "unavailable" || accounts[0].Error != "busy" {
		t.Fatalf("busy response = %#v, truncated=%v", accounts, truncated)
	}
	close(release)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("first provider quota fetch did not finish")
	}
}

func TestProviderQuotaCachePrunesExpiredEntries(t *testing.T) {
	harness := newUserTestHarness(t, true)
	handler := harness.handler
	now := time.Now()
	handler.quotaCache = map[string]providerQuotaCacheEntry{
		"expired": {expiresAt: now.Add(-time.Second), account: providerQuotaAccount{Label: "old"}},
		"live":    {expiresAt: now.Add(time.Minute), account: providerQuotaAccount{Label: "current"}},
	}
	if _, ok := handler.cachedProviderQuota("live"); !ok {
		t.Fatal("cached live quota missing")
	}
	if _, ok := handler.quotaCache["expired"]; ok {
		t.Fatal("expired quota cache entry was not pruned")
	}
	if _, ok := handler.quotaCache["live"]; !ok {
		t.Fatal("live quota cache entry was pruned")
	}
}
