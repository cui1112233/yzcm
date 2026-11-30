package accountcenter

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestYZCMBindingStoreRoundTripsStateWithoutSecrets(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewMySQLStore(db)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec("INSERT INTO account_center_yzcm_bindings").
		WithArgs("lead", "team-a", "42", "lead", YZCMBindingActive, nil, nil, nil, nil, nil, now, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	want := YZCMBinding{Username: "lead", TeamID: "team-a", YZCMUserID: "42", YZCMUsername: "lead", Status: YZCMBindingActive, CreatedAt: now, UpdatedAt: now}
	if err := store.SaveYZCMBinding(context.Background(), want); err != nil {
		t.Fatal(err)
	}

	mock.ExpectQuery("SELECT username,team_id,yzcm_user_id,yzcm_username,status").WithArgs("team-a").WillReturnRows(
		sqlmock.NewRows([]string{"username", "team_id", "yzcm_user_id", "yzcm_username", "status", "last_error_code", "last_error_message", "balance_amount", "balance_updated_at", "last_sync_at", "created_at", "updated_at"}).
			AddRow("lead", "team-a", "42", "lead", "active", nil, nil, nil, nil, nil, now, now),
	)
	got, err := store.YZCMBindingByTeam(context.Background(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != want.Username || got.TeamID != want.TeamID || got.YZCMUserID != want.YZCMUserID || got.Status != want.Status {
		t.Fatalf("binding=%+v want=%+v", got, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
