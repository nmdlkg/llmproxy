package user

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type credentialHealthRefreshExecutor struct {
	coreauth.ProviderExecutor
}

func (credentialHealthRefreshExecutor) Identifier() string { return "claude" }

func (credentialHealthRefreshExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if auth.ID == "retry.json" {
		return nil, &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "private-provider-response"}
	}
	return nil, errors.New(`token refresh failed with status 400: {"error":"invalid_grant","error_description":"Refresh token expired"}`)
}

func TestCredentialHealthIsOwnerScopedAndClearsOnReplacement(t *testing.T) {
	harness := newUserTestHarness(t, true)
	harness.manager.RegisterExecutor(credentialHealthRefreshExecutor{})
	harness.writeCredential(t, "expired.json", "user-a", true)
	harness.writeCredential(t, "retry.json", "user-a", false)
	harness.writeCredential(t, "other-owner.json", "user-b", true)

	for _, name := range []string{"expired.json", "retry.json", "other-owner.json"} {
		if _, errRefresh := harness.manager.ForceRefreshAuth(context.Background(), name); errRefresh == nil {
			t.Fatalf("refresh for %q unexpectedly succeeded", name)
		}
	}

	type health struct {
		ID             string `json:"id"`
		RequiresSignIn bool   `json:"requires_sign_in"`
		RenewalState   string `json:"renewal_state"`
	}
	list := func() map[string]health {
		t.Helper()
		response := harness.request(t, "user-a", http.MethodGet, "/v0/user/credentials", nil)
		if response.Code != http.StatusOK {
			t.Fatalf("list status = %d", response.Code)
		}
		for _, private := range []string{"other-owner.json", "private-provider-response", "provider-secret", "refresh_token", "refresh_error"} {
			if strings.Contains(response.Body.String(), private) {
				t.Fatalf("credential health response exposed %q", private)
			}
		}
		var payload struct {
			Credentials []health `json:"credentials"`
		}
		if errDecode := json.Unmarshal(response.Body.Bytes(), &payload); errDecode != nil {
			t.Fatalf("decode credential health: %v", errDecode)
		}
		result := make(map[string]health, len(payload.Credentials))
		for _, entry := range payload.Credentials {
			result[entry.ID] = entry
		}
		return result
	}
	before := list()
	if invalid := before["expired.json"]; !invalid.RequiresSignIn || invalid.RenewalState != coreauth.RenewalStateSignInRequired {
		t.Fatalf("invalid credential health = %+v", invalid)
	}
	if retry := before["retry.json"]; retry.RequiresSignIn || retry.RenewalState != coreauth.RenewalStateRetryScheduled {
		t.Fatalf("retrying credential health = %+v", retry)
	}
	deleted := harness.request(t, "user-a", http.MethodDelete, "/v0/user/credentials/expired.json", nil)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete status = %d", deleted.Code)
	}
	uploaded := harness.request(t, "user-a", http.MethodPost, "/v0/user/credentials?name=expired.json", []byte(`{"type":"claude","access_token":"new-token","refresh_token":"new-refresh"}`))
	if uploaded.Code != http.StatusCreated {
		t.Fatalf("replacement status = %d", uploaded.Code)
	}
	after := list()
	if replacement := after["expired.json"]; replacement.RequiresSignIn || replacement.RenewalState != coreauth.RenewalStateAwaitingFirstRenewal {
		t.Fatalf("replacement credential health = %+v", replacement)
	}
	if after["retry.json"] != before["retry.json"] {
		t.Fatal("replacing a credential changed another credential's health")
	}
}
