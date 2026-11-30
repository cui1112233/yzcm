package yzcmadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotConfigured = errors.New("YZCM administrator is not configured")
	ErrNotFound      = errors.New("YZCM account not found")
	ErrUnauthorized  = errors.New("YZCM administrator authentication failed")
	ErrConflict      = errors.New("YZCM account already exists")
	ErrUnavailable   = errors.New("YZCM administrator service unavailable")
)

type Config struct {
	BaseURL, Username, Password string
	Client                      *http.Client
}

type User struct {
	ID       string
	Username string
	Quota    string
}

type CreateUserInput struct {
	Username, Password string
}

type Balance struct {
	Amount string
}

type Client interface {
	FindUser(context.Context, string) (User, error)
	CreateUser(context.Context, CreateUserInput) (User, error)
	ChangePassword(context.Context, string, string) error
	Balance(context.Context, string) (Balance, error)
}

type client struct {
	baseURL, username, password string
	httpClient                  *http.Client
	mu                          sync.Mutex
	loggedIn                    bool
}

func NewClient(config Config) Client {
	base := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	transport := http.DefaultTransport
	checkRedirect := http.DefaultClient.CheckRedirect
	if config.Client != nil {
		if config.Client.Transport != nil {
			transport = config.Client.Transport
		}
		checkRedirect = config.Client.CheckRedirect
	}
	jar, _ := cookiejar.New(nil)
	return &client{
		baseURL:    base,
		username:   strings.TrimSpace(config.Username),
		password:   config.Password,
		httpClient: &http.Client{Transport: transport, Jar: jar, CheckRedirect: checkRedirect},
	}
}

type envelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *client) configured() bool {
	if c.baseURL == "" || c.username == "" || c.password == "" {
		return false
	}
	u, err := url.Parse(c.baseURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (c *client) login(ctx context.Context) error {
	if !c.configured() {
		return ErrNotConfigured
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loggedIn {
		return nil
	}
	payload := map[string]any{"username": c.username, "password": c.password}
	status, response, err := c.send(ctx, http.MethodPost, "/api/user/login", payload)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden || !response.Success {
		return ErrUnauthorized
	}
	c.loggedIn = true
	return nil
}

func (c *client) request(ctx context.Context, method, path string, payload any) (envelope, error) {
	if err := c.login(ctx); err != nil {
		return envelope{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		status, response, err := c.send(ctx, method, path, payload)
		if err != nil {
			return envelope{}, err
		}
		if status != http.StatusUnauthorized && status != http.StatusForbidden {
			if status == http.StatusConflict || (!response.Success && conflictMessage(response.Message)) {
				return envelope{}, ErrConflict
			}
			if status < 200 || status >= 300 || !response.Success {
				return envelope{}, ErrUnavailable
			}
			return response, nil
		}
		c.mu.Lock()
		c.loggedIn = false
		c.mu.Unlock()
		if attempt == 0 {
			if err := c.login(ctx); err != nil {
				return envelope{}, err
			}
		}
	}
	return envelope{}, ErrUnauthorized
}

func (c *client) send(ctx context.Context, method, path string, payload any) (int, envelope, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var body bytes.Buffer
	if payload != nil {
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			return 0, envelope{}, ErrUnavailable
		}
	}
	req, err := http.NewRequestWithContext(callCtx, method, c.baseURL+path, &body)
	if err != nil {
		return 0, envelope{}, ErrUnavailable
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.httpClient.Do(req)
	if err != nil {
		return 0, envelope{}, fmt.Errorf("%w: request failed", ErrUnavailable)
	}
	defer res.Body.Close()
	var response envelope
	decoder := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20))
	decoder.UseNumber()
	if err := decoder.Decode(&response); err != nil {
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusConflict {
			return res.StatusCode, response, nil
		}
		return res.StatusCode, envelope{}, fmt.Errorf("%w: invalid response", ErrUnavailable)
	}
	return res.StatusCode, response, nil
}

func conflictMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "duplicate") || strings.Contains(lower, "already") || strings.Contains(message, "已存在")
}

func (c *client) FindUser(ctx context.Context, username string) (User, error) {
	response, err := c.request(ctx, http.MethodGet, "/api/user/search?keyword="+url.QueryEscape(strings.TrimSpace(username)), nil)
	if err != nil {
		return User{}, err
	}
	users, err := decodeUsers(response.Data)
	if err != nil {
		return User{}, err
	}
	for _, user := range users {
		if user.Username == username {
			return user, nil
		}
	}
	return User{}, ErrNotFound
}

func (c *client) CreateUser(ctx context.Context, input CreateUserInput) (User, error) {
	payload := map[string]any{"username": strings.TrimSpace(input.Username), "password": input.Password, "role": 1, "status": 1, "quota": 0}
	if _, err := c.request(ctx, http.MethodPost, "/api/user/", payload); err != nil {
		return User{}, err
	}
	return c.FindUser(ctx, input.Username)
}

func (c *client) ChangePassword(ctx context.Context, userID, password string) error {
	id, err := strconv.ParseInt(userID, 10, 64)
	var value any = userID
	if err == nil {
		value = id
	}
	_, err = c.request(ctx, http.MethodPut, "/api/user/", map[string]any{"id": value, "password": password})
	return err
}

func (c *client) Balance(ctx context.Context, userID string) (Balance, error) {
	userResponse, err := c.request(ctx, http.MethodGet, "/api/user/"+url.PathEscape(userID), nil)
	if err != nil {
		return Balance{}, err
	}
	var userPayload struct {
		Quota json.Number `json:"quota"`
	}
	if err := decodeData(userResponse.Data, &userPayload); err != nil {
		return Balance{}, err
	}
	ratioResponse, err := c.request(ctx, http.MethodGet, "/api/ratio_config", nil)
	if err != nil {
		return Balance{}, err
	}
	var ratioPayload struct {
		QuotaPerUnit json.Number `json:"quota_per_unit"`
	}
	if err := decodeData(ratioResponse.Data, &ratioPayload); err != nil {
		return Balance{}, err
	}
	quota, ok := new(big.Rat).SetString(userPayload.Quota.String())
	if !ok {
		return Balance{}, ErrUnavailable
	}
	unit, ok := new(big.Rat).SetString(ratioPayload.QuotaPerUnit.String())
	if !ok || unit.Sign() <= 0 {
		return Balance{}, ErrUnavailable
	}
	return Balance{Amount: new(big.Rat).Quo(quota, unit).FloatString(2)}, nil
}

func decodeData(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if len(raw) == 0 || decoder.Decode(target) != nil {
		return ErrUnavailable
	}
	return nil
}

func decodeUsers(raw json.RawMessage) ([]User, error) {
	var payload struct {
		Items []struct {
			ID       json.Number `json:"id"`
			Username string      `json:"username"`
			Quota    json.Number `json:"quota"`
		} `json:"items"`
	}
	if err := decodeData(raw, &payload); err != nil {
		return nil, err
	}
	users := make([]User, 0, len(payload.Items))
	for _, item := range payload.Items {
		users = append(users, User{ID: item.ID.String(), Username: item.Username, Quota: item.Quota.String()})
	}
	return users, nil
}
