package accountcenter

import (
	"context"
	"errors"
	"time"

	"qiantie/backend/internal/yzcmadmin"
)

const (
	FounderUsername     = "choushiyiguai"
	FounderYZCMUsername = "root"
)

type YZCMProvisioner struct {
	Bindings YZCMBindingStore
	Remote   yzcmadmin.Client
	Now      func() time.Time
}

type YZCMProvisioning interface {
	ProvisionNewManager(context.Context, string, string, string) error
	ProvisionPendingLogin(context.Context, Identity, string) error
	ChangePassword(context.Context, string, string) error
}

func (p YZCMProvisioner) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p YZCMProvisioner) ProvisionNewManager(ctx context.Context, username, teamID, password string) error {
	if p.Bindings == nil || p.Remote == nil || username == "" || teamID == "" || password == "" {
		return ErrInvalid
	}
	if current, err := p.Bindings.YZCMBindingByUsername(ctx, username); err == nil && current.Status == YZCMBindingActive && current.TeamID == teamID {
		return nil
	}
	remoteUsername := username
	if username == FounderUsername {
		remoteUsername = FounderYZCMUsername
	}
	now := p.now()
	binding := YZCMBinding{
		Username: username, TeamID: teamID, YZCMUsername: remoteUsername,
		Status: YZCMBindingPending, CreatedAt: now, UpdatedAt: now,
	}
	if err := p.Bindings.SaveYZCMBinding(ctx, binding); err != nil {
		return err
	}
	remoteUser, err := p.Remote.FindUser(ctx, remoteUsername)
	if username == FounderUsername {
		if err != nil {
			return p.fail(ctx, binding, err)
		}
		return p.activate(ctx, binding, remoteUser)
	}
	if err == nil {
		binding.LastErrorCode = "username_conflict"
		binding.LastErrorMessage = "YZCM username is already in use"
		binding.Status = YZCMBindingFailed
		binding.UpdatedAt = p.now()
		_ = p.Bindings.SaveYZCMBinding(ctx, binding)
		return yzcmadmin.ErrConflict
	}
	if !errors.Is(err, yzcmadmin.ErrNotFound) {
		return p.fail(ctx, binding, err)
	}
	remoteUser, err = p.Remote.CreateUser(ctx, yzcmadmin.CreateUserInput{Username: username, Password: password})
	if err != nil {
		return p.fail(ctx, binding, err)
	}
	return p.activate(ctx, binding, remoteUser)
}

func (p YZCMProvisioner) ProvisionPendingLogin(ctx context.Context, identity Identity, password string) error {
	if identity.Role != RoleManager && identity.Role != RoleFounder {
		return nil
	}
	if current, err := p.Bindings.YZCMBindingByUsername(ctx, identity.Username); err == nil && current.Status == YZCMBindingActive {
		return nil
	}
	return p.ProvisionNewManager(ctx, identity.Username, identity.TeamID, password)
}

func (p YZCMProvisioner) BindFounderRoot(ctx context.Context, teamID, password string) error {
	return p.ProvisionNewManager(ctx, FounderUsername, teamID, password)
}

func (p YZCMProvisioner) ChangePassword(ctx context.Context, username, password string) error {
	if p.Bindings == nil || p.Remote == nil || password == "" {
		return ErrInvalid
	}
	binding, err := p.Bindings.YZCMBindingByUsername(ctx, username)
	if errors.Is(err, ErrNotFound) || binding.Status != YZCMBindingActive {
		return nil
	}
	if err != nil {
		return err
	}
	return p.Remote.ChangePassword(ctx, binding.YZCMUserID, password)
}

func (p YZCMProvisioner) activate(ctx context.Context, binding YZCMBinding, user yzcmadmin.User) error {
	now := p.now()
	binding.YZCMUserID = user.ID
	binding.YZCMUsername = user.Username
	binding.Status = YZCMBindingActive
	binding.LastErrorCode = ""
	binding.LastErrorMessage = ""
	binding.LastSyncAt = &now
	binding.UpdatedAt = now
	return p.Bindings.SaveYZCMBinding(ctx, binding)
}

func (p YZCMProvisioner) fail(ctx context.Context, binding YZCMBinding, cause error) error {
	binding.Status = YZCMBindingFailed
	binding.LastErrorCode = provisioningErrorCode(cause)
	binding.LastErrorMessage = "YZCM account provisioning failed"
	binding.UpdatedAt = p.now()
	if err := p.Bindings.SaveYZCMBinding(ctx, binding); err != nil {
		return err
	}
	return cause
}

func provisioningErrorCode(err error) string {
	switch {
	case errors.Is(err, yzcmadmin.ErrNotConfigured):
		return "not_configured"
	case errors.Is(err, yzcmadmin.ErrUnauthorized):
		return "admin_unauthorized"
	case errors.Is(err, yzcmadmin.ErrConflict):
		return "username_conflict"
	default:
		return "remote_unavailable"
	}
}
