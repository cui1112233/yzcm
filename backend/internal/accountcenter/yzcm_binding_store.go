package accountcenter

import (
	"context"
	"database/sql"
)

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *MySQLStore) SaveYZCMBinding(ctx context.Context, binding YZCMBinding) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO account_center_yzcm_bindings
(username,team_id,yzcm_user_id,yzcm_username,status,last_error_code,last_error_message,balance_amount,balance_updated_at,last_sync_at,created_at,updated_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE team_id=VALUES(team_id),yzcm_user_id=VALUES(yzcm_user_id),yzcm_username=VALUES(yzcm_username),
status=VALUES(status),last_error_code=VALUES(last_error_code),last_error_message=VALUES(last_error_message),
balance_amount=VALUES(balance_amount),balance_updated_at=VALUES(balance_updated_at),last_sync_at=VALUES(last_sync_at),updated_at=VALUES(updated_at)`,
		binding.Username, binding.TeamID, nullableString(binding.YZCMUserID), binding.YZCMUsername, binding.Status,
		nullableString(binding.LastErrorCode), nullableString(binding.LastErrorMessage), binding.BalanceAmount,
		binding.BalanceUpdatedAt, binding.LastSyncAt, binding.CreatedAt, binding.UpdatedAt)
	return err
}

const selectYZCMBinding = `SELECT username,team_id,yzcm_user_id,yzcm_username,status,last_error_code,last_error_message,
balance_amount,balance_updated_at,last_sync_at,created_at,updated_at FROM account_center_yzcm_bindings`

func scanYZCMBinding(row *sql.Row) (YZCMBinding, error) {
	var binding YZCMBinding
	var remoteID, errorCode, errorMessage, balance sql.NullString
	var balanceAt, syncAt sql.NullTime
	err := row.Scan(&binding.Username, &binding.TeamID, &remoteID, &binding.YZCMUsername, &binding.Status,
		&errorCode, &errorMessage, &balance, &balanceAt, &syncAt, &binding.CreatedAt, &binding.UpdatedAt)
	if err != nil {
		return binding, recordError(err)
	}
	binding.LastErrorCode = errorCode.String
	binding.YZCMUserID = remoteID.String
	binding.LastErrorMessage = errorMessage.String
	if balance.Valid {
		binding.BalanceAmount = &balance.String
	}
	if balanceAt.Valid {
		binding.BalanceUpdatedAt = &balanceAt.Time
	}
	if syncAt.Valid {
		binding.LastSyncAt = &syncAt.Time
	}
	return binding, nil
}

func (s *MySQLStore) YZCMBindingByTeam(ctx context.Context, teamID string) (YZCMBinding, error) {
	return scanYZCMBinding(s.db.QueryRowContext(ctx, selectYZCMBinding+` WHERE team_id=?`, teamID))
}

func (s *MySQLStore) YZCMBindingByUsername(ctx context.Context, username string) (YZCMBinding, error) {
	return scanYZCMBinding(s.db.QueryRowContext(ctx, selectYZCMBinding+` WHERE username=?`, username))
}
