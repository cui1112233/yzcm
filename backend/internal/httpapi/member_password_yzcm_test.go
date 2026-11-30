package httpapi

import (
	"context"
	"errors"
	"testing"

	ac "qiantie/backend/internal/accountcenter"
	"qiantie/backend/internal/auth"
)

type passwordCoordinatorFixture struct {
	passwords []string
	failFirst bool
	order     *[]string
}

func (f *passwordCoordinatorFixture) ProvisionNewManager(context.Context, string, string, string) error {
	return nil
}
func (f *passwordCoordinatorFixture) ProvisionPendingLogin(context.Context, ac.Identity, string) error {
	return nil
}
func (f *passwordCoordinatorFixture) ChangePassword(_ context.Context, _ string, password string) error {
	f.passwords = append(f.passwords, password)
	if f.order != nil {
		*f.order = append(*f.order, "remote")
	}
	if f.failFirst && len(f.passwords) == 1 {
		return errors.New("remote failed")
	}
	return nil
}

func passwordTestAccount(t *testing.T, password string) *authTestStore {
	t.Helper()
	hash, algorithm, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	return &authTestStore{account: auth.Account{Username: "lead", Active: true, PasswordHash: hash, PasswordAlgorithm: algorithm}}
}

func TestManagerPasswordChangesRemoteBeforeLocal(t *testing.T) {
	order := []string{}
	accounts := passwordTestAccount(t, "old-password")
	accounts.onUpdate = func() { order = append(order, "local") }
	remote := &passwordCoordinatorFixture{order: &order}
	if _, err := changeMemberPassword(context.Background(), "lead", "old-password", "new-password", "", accounts, remote); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "remote" || order[1] != "local" {
		t.Fatalf("order=%v", order)
	}
}

func TestManagerPasswordRemoteFailureKeepsLocalPassword(t *testing.T) {
	accounts := passwordTestAccount(t, "old-password")
	remote := &passwordCoordinatorFixture{failFirst: true}
	if _, err := changeMemberPassword(context.Background(), "lead", "old-password", "new-password", "", accounts, remote); err == nil {
		t.Fatal("expected failure")
	}
	if accounts.updateCalls != 0 || !auth.VerifyPassword("old-password", accounts.account.PasswordHash, accounts.account.PasswordAlgorithm) {
		t.Fatalf("local password changed after remote failure")
	}
}

func TestManagerPasswordLocalFailureRevertsRemote(t *testing.T) {
	accounts := passwordTestAccount(t, "old-password")
	accounts.updateErr = errors.New("mysql failed")
	remote := &passwordCoordinatorFixture{}
	if _, err := changeMemberPassword(context.Background(), "lead", "old-password", "new-password", "", accounts, remote); err == nil {
		t.Fatal("expected failure")
	}
	if len(remote.passwords) != 2 || remote.passwords[0] != "new-password" || remote.passwords[1] != "old-password" {
		t.Fatalf("remote passwords=%v", remote.passwords)
	}
}
