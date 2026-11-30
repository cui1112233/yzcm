package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ac "qiantie/backend/internal/accountcenter"
	"qiantie/backend/internal/auth"
)

type yzcmProvisioningCall struct{ username, teamID, password string }
type yzcmProvisioningFixture struct {
	calls []yzcmProvisioningCall
	err   error
}

func (f *yzcmProvisioningFixture) ProvisionNewManager(_ context.Context, username, teamID, password string) error {
	f.calls = append(f.calls, yzcmProvisioningCall{username, teamID, password})
	return f.err
}
func (f *yzcmProvisioningFixture) ProvisionPendingLogin(_ context.Context, identity ac.Identity, password string) error {
	f.calls = append(f.calls, yzcmProvisioningCall{identity.Username, identity.TeamID, password})
	return f.err
}
func (f *yzcmProvisioningFixture) ChangePassword(_ context.Context, username, password string) error {
	f.calls = append(f.calls, yzcmProvisioningCall{username: username, password: password})
	return f.err
}

func TestCreateManagerDefaultsToCreatingYZCMAccount(t *testing.T) {
	store := &directoryTestStore{directory: ac.AdminDirectory{People: []ac.Identity{{Username: "boss", Role: ac.RoleFounder, Active: true}}}}
	store.resolve = func(_ context.Context, username string) (ac.Identity, error) {
		if username == "boss" {
			return store.directory.People[0], nil
		}
		return ac.Identity{}, ac.ErrNotFound
	}
	provisioner := &yzcmProvisioningFixture{}
	mux := http.NewServeMux()
	registerAccountCenterAdmin(mux, BridgeAuth{Secret: "test", AccountCenterStore: store}, provisioner)
	req := httptest.NewRequest(http.MethodPost, "/api/account-center/admin/teams", strings.NewReader(`{"name":"新队","managerUsername":"newlead","password":"same-password"}`))
	SignBridgeRequest(req, "boss", false, time.Now(), "test")
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK || len(provisioner.calls) != 1 || provisioner.calls[0].username != "newlead" || provisioner.calls[0].password != "same-password" {
		t.Fatalf("response=%d %s calls=%+v", res.Code, res.Body, provisioner.calls)
	}
	if len(store.writes) != 1 || store.writes[0].SkipYZCMBinding {
		t.Fatalf("binding was not enabled by default: %+v", store.writes)
	}
}

func TestCreateManagerCanExplicitlyDisableYZCMCreation(t *testing.T) {
	store := &directoryTestStore{directory: ac.AdminDirectory{People: []ac.Identity{{Username: "boss", Role: ac.RoleFounder, Active: true}}}}
	store.resolve = func(_ context.Context, username string) (ac.Identity, error) { return store.directory.People[0], nil }
	provisioner := &yzcmProvisioningFixture{}
	mux := http.NewServeMux()
	registerAccountCenterAdmin(mux, BridgeAuth{Secret: "test", AccountCenterStore: store}, provisioner)
	req := httptest.NewRequest(http.MethodPost, "/api/account-center/admin/teams", strings.NewReader(`{"name":"新队","managerUsername":"newlead","password":"same-password","createYZCMAccount":false}`))
	SignBridgeRequest(req, "boss", false, time.Now(), "test")
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK || len(provisioner.calls) != 0 || len(store.writes) != 1 || !store.writes[0].SkipYZCMBinding {
		t.Fatalf("response=%d calls=%+v writes=%+v", res.Code, provisioner.calls, store.writes)
	}
}

func TestSuccessfulManagerLoginProvisionsPendingYZCMAccount(t *testing.T) {
	hash, algorithm, err := auth.HashPassword("same-password")
	if err != nil {
		t.Fatal(err)
	}
	accounts := &authTestStore{account: auth.Account{Username: "lead", PasswordHash: hash, PasswordAlgorithm: algorithm, Active: true}}
	center := accountCenterIdentityStore{resolve: func(context.Context, string) (ac.Identity, error) {
		return ac.Identity{Username: "lead", Role: ac.RoleManager, Active: true, TeamID: "team-a"}, nil
	}}
	provisioner := &yzcmProvisioningFixture{err: errors.New("remote temporarily unavailable")}
	mux := http.NewServeMux()
	RegisterAuthRoutes(mux, AuthOptions{Store: accounts, AccountCenterStore: center, YZCMProvisioner: provisioner})
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"lead","password":"same-password"}`)))
	if res.Code != http.StatusOK || len(provisioner.calls) != 1 || provisioner.calls[0].password != "same-password" || !strings.Contains(res.Body.String(), `"yzcmProvisioning":"failed"`) {
		t.Fatalf("response=%d %s calls=%+v", res.Code, res.Body, provisioner.calls)
	}
	if strings.Contains(res.Body.String(), "same-password") || strings.Contains(res.Body.String(), "remote temporarily unavailable") {
		t.Fatalf("login response leaked provisioning detail: %s", res.Body)
	}
}
