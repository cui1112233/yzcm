package accountcenter

import (
	"context"
	"time"
)

type YZCMBindingStatus string

const (
	YZCMBindingPending  YZCMBindingStatus = "pending"
	YZCMBindingActive   YZCMBindingStatus = "active"
	YZCMBindingFailed   YZCMBindingStatus = "failed"
	YZCMBindingDisabled YZCMBindingStatus = "disabled"
)

// YZCMBinding only stores the stable relationship and cached display state.
// Login passwords, access tokens and API keys must never be persisted here.
type YZCMBinding struct {
	Username         string
	TeamID           string
	YZCMUserID       string
	YZCMUsername     string
	Status           YZCMBindingStatus
	LastErrorCode    string
	LastErrorMessage string
	BalanceAmount    *string
	BalanceUpdatedAt *time.Time
	LastSyncAt       *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type YZCMBindingStore interface {
	SaveYZCMBinding(context.Context, YZCMBinding) error
	YZCMBindingByTeam(context.Context, string) (YZCMBinding, error)
	YZCMBindingByUsername(context.Context, string) (YZCMBinding, error)
}
