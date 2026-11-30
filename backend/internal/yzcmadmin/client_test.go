package yzcmadmin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientCreatesUserAndReadsBalanceWithoutLeakingCredentials(t *testing.T) {
	var loginPassword, createdPassword string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/login":
			body, _ := io.ReadAll(r.Body)
			loginPassword = string(body)
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "fixture"})
			_, _ = io.WriteString(w, `{"success":true}`)
		case "/api/user/":
			body, _ := io.ReadAll(r.Body)
			createdPassword = string(body)
			_, _ = io.WriteString(w, `{"success":true}`)
		case "/api/user/search":
			_, _ = io.WriteString(w, `{"success":true,"data":{"items":[{"id":42,"username":"lead","quota":6250000}]}}`)
		case "/api/user/42":
			_, _ = io.WriteString(w, `{"success":true,"data":{"id":42,"username":"lead","quota":6250000}}`)
		case "/api/ratio_config":
			_, _ = io.WriteString(w, `{"success":true,"data":{"quota_per_unit":500000}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClient(Config{BaseURL: server.URL, Username: "root", Password: "admin-secret", Client: server.Client()})
	user, err := client.CreateUser(context.Background(), CreateUserInput{Username: "lead", Password: "member-secret"})
	if err != nil || user.Username != "lead" {
		t.Fatalf("user=%+v err=%v", user, err)
	}
	balance, err := client.Balance(context.Background(), user.ID)
	if err != nil || balance.Amount != "12.50" {
		t.Fatalf("balance=%+v err=%v", balance, err)
	}
	if !strings.Contains(loginPassword, "admin-secret") || !strings.Contains(createdPassword, "member-secret") {
		t.Fatalf("expected credentials were not sent to their intended endpoints")
	}
}

func TestClientReturnsTypedRedactedErrors(t *testing.T) {
	tests := []struct {
		name      string
		handler   http.HandlerFunc
		operation func(Client) error
		want      error
	}{
		{name: "unauthorized", handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, operation: func(c Client) error { _, err := c.FindUser(context.Background(), "lead"); return err }, want: ErrUnauthorized},
		{name: "duplicate", handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/user/login" {
				_, _ = io.WriteString(w, `{"success":true}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `member-secret duplicate`)
		}, operation: func(c Client) error {
			_, err := c.CreateUser(context.Background(), CreateUserInput{Username: "lead", Password: "member-secret"})
			return err
		}, want: ErrConflict},
		{name: "malformed balance", handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/user/login" {
				_, _ = io.WriteString(w, `{"success":true}`)
				return
			}
			if r.URL.Path == "/api/user/42" {
				_, _ = io.WriteString(w, `{"success":true,"data":{"id":42,"quota":"bad"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"success":true,"data":{"quota_per_unit":500000}}`)
		}, operation: func(c Client) error { _, err := c.Balance(context.Background(), "42"); return err }, want: ErrUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			defer server.Close()
			err := test.operation(NewClient(Config{BaseURL: server.URL, Username: "root", Password: "admin-secret", Client: server.Client()}))
			if !errors.Is(err, test.want) {
				t.Fatalf("error=%v want=%v", err, test.want)
			}
			if strings.Contains(err.Error(), "admin-secret") || strings.Contains(err.Error(), "member-secret") {
				t.Fatalf("error leaked credentials: %v", err)
			}
		})
	}
}

func TestClientHonorsContextDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := NewClient(Config{BaseURL: server.URL, Username: "root", Password: "secret", Client: server.Client()}).FindUser(ctx, "lead")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error=%v want unavailable", err)
	}
}
