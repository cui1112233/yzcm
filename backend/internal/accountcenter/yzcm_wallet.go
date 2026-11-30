package accountcenter

import (
	"context"
	"time"

	"qiantie/backend/internal/yzcmadmin"
)

type yzcmWalletBindings interface {
	YZCMBindingByTeam(context.Context, string) (YZCMBinding, error)
	SaveYZCMBinding(context.Context, YZCMBinding) error
}

type YZCMTeamWallet struct {
	bindings yzcmWalletBindings
	remote   yzcmadmin.Client
	now      func() time.Time
}

func NewYZCMTeamWallet(bindings yzcmWalletBindings, remote yzcmadmin.Client, now func() time.Time) EnergyWallet {
	if now == nil {
		now = time.Now
	}
	return &YZCMTeamWallet{bindings: bindings, remote: remote, now: now}
}

func (w *YZCMTeamWallet) ReadTeamBalance(ctx context.Context, teamID string) (EnergyWalletReading, error) {
	if w == nil || w.bindings == nil || w.remote == nil {
		return EnergyWalletReading{Reason: "wallet_unavailable"}, nil
	}
	binding, err := w.bindings.YZCMBindingByTeam(ctx, teamID)
	if err != nil {
		return EnergyWalletReading{Reason: "wallet_pending"}, nil
	}
	switch binding.Status {
	case YZCMBindingPending:
		return EnergyWalletReading{Reason: "wallet_pending"}, nil
	case YZCMBindingFailed, YZCMBindingDisabled:
		return EnergyWalletReading{Reason: "wallet_binding_failed"}, nil
	case YZCMBindingActive:
	default:
		return EnergyWalletReading{Reason: "wallet_binding_failed"}, nil
	}
	if binding.YZCMUserID == "" {
		return EnergyWalletReading{Reason: "wallet_binding_failed"}, nil
	}
	balance, err := w.remote.Balance(ctx, binding.YZCMUserID)
	if err != nil {
		if binding.BalanceAmount != nil && binding.BalanceUpdatedAt != nil {
			return EnergyWalletReading{Amount: *binding.BalanceAmount, Available: true, Stale: true, UpdatedAt: binding.BalanceUpdatedAt}, nil
		}
		return EnergyWalletReading{Reason: "wallet_unavailable"}, nil
	}
	now := w.now().UTC()
	binding.BalanceAmount = &balance.Amount
	binding.BalanceUpdatedAt = &now
	binding.LastSyncAt = &now
	binding.UpdatedAt = now
	if err := w.bindings.SaveYZCMBinding(ctx, binding); err != nil {
		return EnergyWalletReading{Reason: "wallet_error"}, err
	}
	return EnergyWalletReading{Amount: balance.Amount, Available: true, UpdatedAt: &now}, nil
}
