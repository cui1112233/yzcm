package accountcenter

import (
	"context"
	"errors"
	"testing"
	"time"

	"qiantie/backend/internal/yzcmadmin"
)

type bindingMemoryStore struct{ values map[string]YZCMBinding }

func (s *bindingMemoryStore) SaveYZCMBinding(_ context.Context, value YZCMBinding) error {
	if s.values == nil {
		s.values = map[string]YZCMBinding{}
	}
	s.values[value.Username] = value
	return nil
}
func (s *bindingMemoryStore) YZCMBindingByTeam(_ context.Context, team string) (YZCMBinding, error) {
	for _, value := range s.values {
		if value.TeamID == team {
			return value, nil
		}
	}
	return YZCMBinding{}, ErrNotFound
}
func (s *bindingMemoryStore) YZCMBindingByUsername(_ context.Context, username string) (YZCMBinding, error) {
	value, ok := s.values[username]
	if !ok {
		return YZCMBinding{}, ErrNotFound
	}
	return value, nil
}

type yzcmRemoteFixture struct {
	users   map[string]yzcmadmin.User
	created []yzcmadmin.CreateUserInput
}

func (f *yzcmRemoteFixture) FindUser(_ context.Context, username string) (yzcmadmin.User, error) {
	user, ok := f.users[username]
	if !ok {
		return yzcmadmin.User{}, yzcmadmin.ErrNotFound
	}
	return user, nil
}
func (f *yzcmRemoteFixture) CreateUser(_ context.Context, input yzcmadmin.CreateUserInput) (yzcmadmin.User, error) {
	f.created = append(f.created, input)
	user := yzcmadmin.User{ID: "42", Username: input.Username}
	if f.users == nil {
		f.users = map[string]yzcmadmin.User{}
	}
	f.users[input.Username] = user
	return user, nil
}
func (f *yzcmRemoteFixture) ChangePassword(context.Context, string, string) error { return nil }
func (f *yzcmRemoteFixture) Balance(context.Context, string) (yzcmadmin.Balance, error) {
	return yzcmadmin.Balance{}, nil
}

func TestProvisioningBindsFounderToRootWithoutCreatingUser(t *testing.T) {
	bindings := &bindingMemoryStore{}
	remote := &yzcmRemoteFixture{users: map[string]yzcmadmin.User{"root": {ID: "1", Username: "root"}}}
	service := YZCMProvisioner{Bindings: bindings, Remote: remote, Now: func() time.Time { return time.Unix(10, 0).UTC() }}
	if err := service.ProvisionNewManager(context.Background(), FounderUsername, "founder-team", "same-password"); err != nil {
		t.Fatal(err)
	}
	binding := bindings.values[FounderUsername]
	if binding.Status != YZCMBindingActive || binding.YZCMUsername != "root" || binding.YZCMUserID != "1" || len(remote.created) != 0 {
		t.Fatalf("binding=%+v created=%+v", binding, remote.created)
	}
}

func TestProvisioningCreatesManagerWithSameCredentials(t *testing.T) {
	bindings := &bindingMemoryStore{}
	remote := &yzcmRemoteFixture{users: map[string]yzcmadmin.User{}}
	service := YZCMProvisioner{Bindings: bindings, Remote: remote}
	if err := service.ProvisionNewManager(context.Background(), "lead", "team-a", "same-password"); err != nil {
		t.Fatal(err)
	}
	if len(remote.created) != 1 || remote.created[0].Username != "lead" || remote.created[0].Password != "same-password" || bindings.values["lead"].Status != YZCMBindingActive {
		t.Fatalf("created=%+v binding=%+v", remote.created, bindings.values["lead"])
	}
}

func TestProvisioningDoesNotAutoBindExistingSameName(t *testing.T) {
	bindings := &bindingMemoryStore{}
	remote := &yzcmRemoteFixture{users: map[string]yzcmadmin.User{"lead": {ID: "99", Username: "lead"}}}
	service := YZCMProvisioner{Bindings: bindings, Remote: remote}
	err := service.ProvisionNewManager(context.Background(), "lead", "team-a", "same-password")
	if !errors.Is(err, yzcmadmin.ErrConflict) || bindings.values["lead"].Status != YZCMBindingFailed || bindings.values["lead"].LastErrorCode != "username_conflict" || len(remote.created) != 0 {
		t.Fatalf("error=%v binding=%+v created=%+v", err, bindings.values["lead"], remote.created)
	}
}

func TestPendingManagerLoginRetriesProvisioning(t *testing.T) {
	bindings := &bindingMemoryStore{values: map[string]YZCMBinding{"lead": {Username: "lead", TeamID: "team-a", YZCMUsername: "lead", Status: YZCMBindingPending}}}
	remote := &yzcmRemoteFixture{users: map[string]yzcmadmin.User{}}
	service := YZCMProvisioner{Bindings: bindings, Remote: remote}
	if err := service.ProvisionPendingLogin(context.Background(), Identity{Username: "lead", Role: RoleManager, TeamID: "team-a"}, "same-password"); err != nil {
		t.Fatal(err)
	}
	if bindings.values["lead"].Status != YZCMBindingActive || len(remote.created) != 1 {
		t.Fatalf("binding=%+v", bindings.values["lead"])
	}
}
