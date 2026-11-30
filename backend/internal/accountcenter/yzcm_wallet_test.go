package accountcenter

import (
	"context"
	"errors"
	"testing"
	"time"

	"qiantie/backend/internal/yzcmadmin"
)

type walletRemoteFixture struct {
	balances map[string]string
	err      error
	ids      []string
}

func (f *walletRemoteFixture) FindUser(context.Context, string) (yzcmadmin.User, error) {
	return yzcmadmin.User{}, nil
}
func (f *walletRemoteFixture) CreateUser(context.Context, yzcmadmin.CreateUserInput) (yzcmadmin.User, error) {
	return yzcmadmin.User{}, nil
}
func (f *walletRemoteFixture) ChangePassword(context.Context, string, string) error { return nil }
func (f *walletRemoteFixture) Balance(_ context.Context, id string) (yzcmadmin.Balance, error) {
	f.ids = append(f.ids, id)
	if f.err != nil {
		return yzcmadmin.Balance{}, f.err
	}
	return yzcmadmin.Balance{Amount: f.balances[id]}, nil
}

func TestYZCMTeamWalletReadsOnlyBoundManagerBalance(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	store := &bindingMemoryStore{values: map[string]YZCMBinding{
		"lead-a": {Username: "lead-a", TeamID: "team-a", YZCMUserID: "41", Status: YZCMBindingActive},
		"lead-b": {Username: "lead-b", TeamID: "team-b", YZCMUserID: "42", Status: YZCMBindingActive},
	}}
	remote := &walletRemoteFixture{balances: map[string]string{"41": "10.50", "42": "99.00"}}
	reading, err := NewYZCMTeamWallet(store, remote, func() time.Time { return now }).ReadTeamBalance(context.Background(), "team-a")
	if err != nil || reading.Amount != "10.50" || len(remote.ids) != 1 || remote.ids[0] != "41" {
		t.Fatalf("reading=%+v ids=%v err=%v", reading, remote.ids, err)
	}
}

func TestYZCMTeamWalletReturnsLastGoodBalanceAsStale(t *testing.T) {
	updated := time.Unix(50, 0).UTC()
	amount := "8.25"
	store := &bindingMemoryStore{values: map[string]YZCMBinding{"lead": {Username: "lead", TeamID: "team-a", YZCMUserID: "42", Status: YZCMBindingActive, BalanceAmount: &amount, BalanceUpdatedAt: &updated}}}
	reading, err := NewYZCMTeamWallet(store, &walletRemoteFixture{err: errors.New("offline")}, nil).ReadTeamBalance(context.Background(), "team-a")
	if err != nil || !reading.Stale || !reading.Available || reading.Amount != amount || reading.UpdatedAt == nil || !reading.UpdatedAt.Equal(updated) {
		t.Fatalf("reading=%+v err=%v", reading, err)
	}
}

func TestYZCMTeamWalletExplainsPendingAndFailedBindings(t *testing.T) {
	for status, reason := range map[YZCMBindingStatus]string{YZCMBindingPending: "wallet_pending", YZCMBindingFailed: "wallet_binding_failed", YZCMBindingDisabled: "wallet_binding_failed"} {
		store := &bindingMemoryStore{values: map[string]YZCMBinding{"lead": {Username: "lead", TeamID: "team-a", Status: status}}}
		reading, err := NewYZCMTeamWallet(store, &walletRemoteFixture{}, nil).ReadTeamBalance(context.Background(), "team-a")
		if err != nil || reading.Reason != reason {
			t.Fatalf("status=%s reading=%+v err=%v", status, reading, err)
		}
	}
}

func TestFounderTeamWalletReadsRoot(t *testing.T) {
	store := &bindingMemoryStore{values: map[string]YZCMBinding{FounderUsername: {Username: FounderUsername, TeamID: "root-team", YZCMUserID: "1", YZCMUsername: "root", Status: YZCMBindingActive}}}
	remote := &walletRemoteFixture{balances: map[string]string{"1": "100.00"}}
	reading, err := NewYZCMTeamWallet(store, remote, nil).ReadTeamBalance(context.Background(), "root-team")
	if err != nil || reading.Amount != "100.00" || len(remote.ids) != 1 || remote.ids[0] != "1" {
		t.Fatalf("reading=%+v ids=%v err=%v", reading, remote.ids, err)
	}
}
