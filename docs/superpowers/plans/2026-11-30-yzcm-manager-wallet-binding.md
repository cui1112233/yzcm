# Manager YZCM Wallet Binding Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give every manager a same-credential YZCM account, bind each managed team to that wallet, and show its real balance in Personal Center.

**Architecture:** Add a MySQL-backed binding repository, a server-only YZCM administration client, and a provisioning service shared by manager creation, login, and password changes. Replace the production `UnavailableEnergyWallet` with a team-scoped wallet adapter that reads the bound manager account and keeps the last successful balance as a stale fallback.

**Tech Stack:** Go 1.24, MySQL migrations and repositories, `net/http`, React 18, Ant Design, Node source/browser tests, Go `httptest` and `sqlmock`.

## Global Constraints

- Work directly on `v88`; do not create another branch or worktree.
- Backend code stays under `backend`; frontend code stays under `frontend`.
- Passwords may exist only in the current request memory. Never store plaintext in MySQL, Redis, logs, audit text, or retry jobs.
- Ordinary managers use the same username and password in both systems.
- `choushiyiguai` binds to the existing YZCM account `root`; never create a second account for it.
- Each team reads only its current manager's wallet. Never add balances from different wallets.
- Existing managers are provisioned on their next successful password login.
- A password change updates YZCM and the local account together, with explicit compensation when the local write fails.
- Do not push or deploy until the user explicitly asks after local acceptance.

---

### Task 1: Binding schema and repository

**Files:**
- Modify: `backend/internal/storage/account_center_energy_schema.go`
- Modify: `backend/internal/storage/account_center_energy_schema_test.go`
- Create: `backend/internal/accountcenter/yzcm_binding.go`
- Create: `backend/internal/accountcenter/yzcm_binding_store.go`
- Create: `backend/internal/accountcenter/yzcm_binding_store_test.go`

**Interfaces:**
- Produces: `YZCMBinding`, `YZCMBindingStore`, `MySQLYZCMBindingStore`, and migration `8800412`.
- Consumes: existing `storage.Migration`, `account_center_teams`, and `account_center_audit_events`.

- [ ] **Step 1: Write failing migration and repository tests**

```go
func TestAccountCenterEnergyRegistersManagerWalletBindingMigration(t *testing.T) {
    var found bool
    for _, migration := range AccountCenterEnergyMigrations() {
        if migration.Version == 8800412 { found = true }
    }
    if !found { t.Fatal("manager wallet binding migration missing") }
}

func TestYZCMBindingStoreRoundTripsStateWithoutSecrets(t *testing.T) {
    want := YZCMBinding{Username: "lead", TeamID: "team-a", YZCMUserID: "42", YZCMUsername: "lead", Status: YZCMBindingActive}
    if err := store.SaveYZCMBinding(ctx, want); err != nil { t.Fatal(err) }
    got, err := store.YZCMBindingByTeam(ctx, "team-a")
    if err != nil || got != want { t.Fatalf("got=%+v err=%v", got, err) }
}
```

- [ ] **Step 2: Run the focused tests and verify they fail**

Run: `cd backend; go test ./internal/storage ./internal/accountcenter -run "ManagerWalletBinding|YZCMBinding" -count=1`

Expected: FAIL because migration `8800412` and binding types do not exist.

- [ ] **Step 3: Add the frozen migration and focused repository**

```go
const managerWalletBindingStatement = `CREATE TABLE account_center_yzcm_bindings (
 username VARCHAR(32) PRIMARY KEY,
 team_id VARCHAR(64) NULL,
 yzcm_user_id VARCHAR(191) NULL,
 yzcm_username VARCHAR(191) NOT NULL,
 status ENUM('pending','active','failed','disabled') NOT NULL,
 last_error_code VARCHAR(64) NULL,
 last_error_message VARCHAR(500) NULL,
 balance_amount DECIMAL(40,10) NULL,
 balance_updated_at DATETIME(6) NULL,
 last_sync_at DATETIME(6) NULL,
 created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
 UNIQUE KEY account_center_yzcm_team (team_id),
 CONSTRAINT account_center_yzcm_username_fk FOREIGN KEY (username) REFERENCES accounts(username),
 CONSTRAINT account_center_yzcm_team_fk FOREIGN KEY (team_id) REFERENCES account_center_teams(id)
) ENGINE=InnoDB`
```

Define repository methods `YZCMBindingByUsername`, `YZCMBindingByTeam`, `SaveYZCMBinding`, `SetYZCMBindingFailure`, and `UpdateYZCMBalance`. SQL must enumerate columns and must never contain a password or access token column.

- [ ] **Step 4: Run focused and migration tests**

Run: `cd backend; go test ./internal/storage ./internal/accountcenter -run "ManagerWalletBinding|YZCMBinding" -count=1`

Expected: PASS.

- [ ] **Step 5: Commit the schema unit**

```powershell
git add backend/internal/storage/account_center_energy_schema.go backend/internal/storage/account_center_energy_schema_test.go backend/internal/accountcenter/yzcm_binding.go backend/internal/accountcenter/yzcm_binding_store.go backend/internal/accountcenter/yzcm_binding_store_test.go
git commit -m "feat(account): store manager YZCM wallet bindings"
```

---

### Task 2: Server-only YZCM administration client

**Files:**
- Create: `backend/internal/yzcmadmin/client.go`
- Create: `backend/internal/yzcmadmin/client_test.go`
- Modify: `backend/internal/config/config.go`
- Modify: `backend/internal/app/app.go`

**Interfaces:**
- Produces: `yzcmadmin.Client` with `FindUser`, `CreateUser`, `ChangePassword`, and `Balance`.
- Produces: config values `YZCM_ADMIN_BASE_URL`, `YZCM_ADMIN_USERNAME`, and `YZCM_ADMIN_PASSWORD` read only by the Go server.
- Consumes: the deployed New API management routes `POST /api/user/login`, `GET /api/user/search?keyword=<username>`, `POST /api/user/`, `PUT /api/user/`, `GET /api/user/{id}`, and public `GET /api/ratio_config`, using a cookie-bearing `http.Client`.

- [ ] **Step 1: Write transport contract tests**

```go
func TestClientCreatesUserAndReadsBalanceWithoutLeakingCredentials(t *testing.T) {
    server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/api/user/login": http.SetCookie(w, &http.Cookie{Name: "session", Value: "fixture"}); io.WriteString(w, `{"success":true}`)
        case "/api/user/": io.WriteString(w, `{"success":true}`)
        case "/api/user/search": io.WriteString(w, `{"success":true,"data":{"items":[{"id":42,"username":"lead","quota":6250000}]}}`)
        case "/api/user/42": io.WriteString(w, `{"success":true,"data":{"id":42,"username":"lead","quota":6250000}}`)
        case "/api/ratio_config": io.WriteString(w, `{"success":true,"data":{"quota_per_unit":500000}}`)
        default: http.NotFound(w, r)
        }
    }))
    defer server.Close()
    client := NewClient(Config{BaseURL: server.URL, Username: "root", Password: "fixture-only", Client: server.Client()})
    user, err := client.CreateUser(context.Background(), CreateUserInput{Username: "lead", Password: "same-password"})
    if err != nil || user.Username != "lead" { t.Fatalf("user=%+v err=%v", user, err) }
    balance, err := client.Balance(context.Background(), user.ID)
    if err != nil || balance.Amount != "12.50" { t.Fatalf("balance=%+v err=%v", balance, err) }
}
```

Also test timeout, unauthorized administrator, duplicate username, malformed balance, and redacted error messages.

- [ ] **Step 2: Run the client tests and verify they fail**

Run: `cd backend; go test ./internal/yzcmadmin -count=1`

Expected: FAIL because the package is absent.

- [ ] **Step 3: Implement the client**

```go
type Client interface {
    FindUser(context.Context, string) (User, error)
    CreateUser(context.Context, CreateUserInput) (User, error)
    ChangePassword(context.Context, string, string) error
    Balance(context.Context, string) (Balance, error)
}
```

Use a five-second request timeout, a cookie jar scoped to the configured host, strict JSON decoding, a single login refresh on `401`, and typed errors `ErrNotConfigured`, `ErrUnauthorized`, `ErrConflict`, and `ErrUnavailable`. Error strings must not include request bodies, passwords, cookies, or authorization headers.

- [ ] **Step 4: Wire configuration without exposing it through runtime APIs**

Read the three environment variables in `internal/config/config.go`, construct the client in `app.go`, and pass the interface through `httpapi.RouterOptions`. Do not add the values to `/api/runtime-build-info` or any frontend configuration response. Convert New API's integer `quota` using the returned `quota_per_unit`; the fixture above therefore yields `12.50` YZCM currency units and `12.50` energy.

- [ ] **Step 5: Run focused tests**

Run: `cd backend; go test ./internal/yzcmadmin ./internal/app -run "YZCM|Config" -count=1`

Expected: PASS.

- [ ] **Step 6: Commit the client unit**

```powershell
git add backend/internal/yzcmadmin backend/internal/config/config.go backend/internal/app/app.go
git commit -m "feat(account): add server-side YZCM admin client"
```

---

### Task 3: Provisioning service and founder mapping

**Files:**
- Create: `backend/internal/accountcenter/yzcm_provisioning.go`
- Create: `backend/internal/accountcenter/yzcm_provisioning_test.go`
- Modify: `backend/internal/accountcenter/admin.go`
- Modify: `backend/internal/accountcenter/admin_test.go`

**Interfaces:**
- Consumes: `YZCMBindingStore` from Task 1 and `yzcmadmin.Client` from Task 2 through a small local interface.
- Produces: `ProvisionNewManager(ctx, username, teamID, password)`, `ProvisionPendingLogin(ctx, Identity, password)`, and `BindFounderRoot(ctx)`.

- [ ] **Step 1: Write state-machine tests**

```go
func TestProvisioningBindsFounderToRootWithoutCreatingUser(t *testing.T) { /* assert FindUser("root"), zero CreateUser calls, active binding */ }
func TestProvisioningCreatesManagerWithSameCredentials(t *testing.T) { /* assert username and password passed once, active binding */ }
func TestProvisioningDoesNotAutoBindExistingSameName(t *testing.T) { /* assert failed/conflict binding */ }
func TestPendingManagerLoginRetriesProvisioning(t *testing.T) { /* pending -> active */ }
```

- [ ] **Step 2: Run tests and verify they fail**

Run: `cd backend; go test ./internal/accountcenter -run "Provisioning|FounderRoot|PendingManager" -count=1`

Expected: FAIL because the service is absent.

- [ ] **Step 3: Implement the provisioning state machine**

```go
const FounderUsername = "choushiyiguai"
const FounderYZCMUsername = "root"

type YZCMProvisioner struct { Bindings YZCMBindingStore; Remote YZCMAccountClient; Audit AuditWriter }
```

Create a pending binding before remote work. Use the remote stable user ID as the idempotency result. A duplicate username becomes `failed/username_conflict`; it is never silently adopted. Audit only usernames, team IDs, state transitions, and public error codes.

- [ ] **Step 4: Add explicit pending bindings for manager creation and promotion**

Extend the account-center admin change transaction so `create_manager` and `set_manager` create or update a pending binding in the same MySQL transaction as the role change. Ordinary members and developers without managed teams do not receive bindings.

- [ ] **Step 5: Run focused tests**

Run: `cd backend; go test ./internal/accountcenter -run "Provisioning|FounderRoot|PendingManager|SetManager" -count=1`

Expected: PASS.

- [ ] **Step 6: Commit the provisioning unit**

```powershell
git add backend/internal/accountcenter/yzcm_provisioning.go backend/internal/accountcenter/yzcm_provisioning_test.go backend/internal/accountcenter/admin.go backend/internal/accountcenter/admin_test.go
git commit -m "feat(account): provision manager YZCM identities"
```

---

### Task 4: Manager creation and login auto-provisioning

**Files:**
- Modify: `backend/internal/httpapi/account_center_admin.go`
- Modify: `backend/internal/httpapi/account_center_admin_test.go`
- Modify: `backend/internal/httpapi/auth.go`
- Modify: `backend/internal/httpapi/auth_test.go`
- Modify: `backend/internal/httpapi/router.go`

**Interfaces:**
- Consumes: provisioning service from Task 3 through `RouterOptions.YZCMProvisioner`.
- Produces: manager-create input `createYZCMAccount` and non-blocking login provisioning result.

- [ ] **Step 1: Add failing HTTP tests**

```go
func TestCreateManagerDefaultsToCreatingYZCMAccount(t *testing.T) { /* omit flag; assert same request password reaches provisioner */ }
func TestCreateManagerCanExplicitlyDisableYZCMCreation(t *testing.T) { /* flag false; assert no remote create */ }
func TestSuccessfulManagerLoginProvisionsPendingYZCMAccount(t *testing.T) { /* valid login still succeeds; pending -> active */ }
func TestProvisioningFailureDoesNotLogOrReturnPassword(t *testing.T) { /* response contains public status only */ }
```

- [ ] **Step 2: Run tests and verify they fail**

Run: `cd backend; go test ./internal/httpapi -run "CreateManager.*YZCM|ManagerLoginProvisions|ProvisioningFailure" -count=1`

Expected: FAIL because routes do not invoke provisioning.

- [ ] **Step 3: Integrate manager creation**

Add `CreateYZCMAccount *bool` to the admin input and normalize nil to true only for manager creation. Pass the existing request password directly to `ProvisionNewManager`; do not add it to `AdminChange`, audit payloads, or returned JSON beyond the existing local password hash.

- [ ] **Step 4: Integrate post-password-verification login provisioning**

After local password and MFA verification succeed, resolve the formal identity. If it is a manager with `pending` or retryable `failed` binding, call `ProvisionPendingLogin` with the current request password. Provisioning failure must not invalidate a valid local login; include only a safe `yzcmProvisioning` status in the login response.

- [ ] **Step 5: Run route and security tests**

Run: `cd backend; go test ./internal/httpapi -run "AuthRoutes|CreateManager.*YZCM|ManagerLoginProvisions|ProvisioningFailure|LoginRateLimit" -count=1`

Expected: PASS.

- [ ] **Step 6: Commit the route unit**

```powershell
git add backend/internal/httpapi/account_center_admin.go backend/internal/httpapi/account_center_admin_test.go backend/internal/httpapi/auth.go backend/internal/httpapi/auth_test.go backend/internal/httpapi/router.go
git commit -m "feat(account): provision YZCM accounts in manager flows"
```

---

### Task 5: Password synchronization and compensation

**Files:**
- Modify: `backend/internal/httpapi/member_profile.go`
- Modify: `backend/internal/httpapi/member_profile_test.go`
- Modify: `backend/internal/httpapi/account_recovery_compat.go`
- Modify: `backend/internal/httpapi/account_recovery_compat_test.go`

**Interfaces:**
- Consumes: `YZCMProvisioner.ChangePassword(ctx, username, oldPassword, newPassword)`.
- Produces: one coordinated password-change path for ordinary signed-in manager changes and recovery resets.

- [ ] **Step 1: Write failure-order and compensation tests**

```go
func TestManagerPasswordChangesRemoteBeforeLocal(t *testing.T) { /* assert call order remote -> local */ }
func TestManagerPasswordRemoteFailureKeepsLocalPassword(t *testing.T) { /* old local password remains valid */ }
func TestManagerPasswordLocalFailureRevertsRemote(t *testing.T) { /* remote sees new then old */ }
func TestFounderRootPasswordChangeRequiresExplicitConfirmation(t *testing.T) { /* missing confirmation -> 400 */ }
```

- [ ] **Step 2: Run tests and verify they fail**

Run: `cd backend; go test ./internal/httpapi -run "ManagerPassword|FounderRootPassword" -count=1`

Expected: FAIL because password changes only update the local store.

- [ ] **Step 3: Implement coordinated password change**

Refactor `changeMemberPassword` to accept a password coordinator. For active manager bindings: verify local old password, change remote to the new password, update the local hash, and revert remote to the old password if the local write fails. Revoke other sessions only after both writes succeed. Founder/root requests require `confirmRootSync: true`.

- [ ] **Step 4: Cover password reset semantics**

Recovery cannot know the old plaintext password. For an active manager binding, perform the supported root-admin password reset remotely, then update the local hash. If the local write fails, mark the binding `failed/password_sync_inconsistent`, disable further password changes, and emit a high-priority audit event; do not claim success.

- [ ] **Step 5: Run security-focused tests**

Run: `cd backend; go test ./internal/httpapi -run "Password|Recovery|Impersonation|Session" -count=1`

Expected: PASS.

- [ ] **Step 6: Commit the password unit**

```powershell
git add backend/internal/httpapi/member_profile.go backend/internal/httpapi/member_profile_test.go backend/internal/httpapi/account_recovery_compat.go backend/internal/httpapi/account_recovery_compat_test.go
git commit -m "feat(account): synchronize manager passwords with YZCM"
```

---

### Task 6: Real team wallet adapter

**Files:**
- Create: `backend/internal/accountcenter/yzcm_wallet.go`
- Create: `backend/internal/accountcenter/yzcm_wallet_test.go`
- Modify: `backend/internal/httpapi/account_center_energy.go`
- Modify: `backend/internal/httpapi/account_center_energy_test.go`
- Modify: `backend/internal/httpapi/router.go`
- Modify: `backend/internal/app/app.go`

**Interfaces:**
- Consumes: binding repository and `yzcmadmin.Client.Balance`.
- Produces: `accountcenter.NewYZCMTeamWallet(bindings, remote, now)` implementing `EnergyWallet`.

- [ ] **Step 1: Write adapter tests**

```go
func TestYZCMTeamWalletReadsOnlyBoundManagerBalance(t *testing.T) { /* two teams, two remote IDs, no sum */ }
func TestYZCMTeamWalletReturnsLastGoodBalanceAsStale(t *testing.T) { /* remote failure after one success */ }
func TestYZCMTeamWalletExplainsPendingAndFailedBindings(t *testing.T) { /* public reasons */ }
func TestFounderTeamWalletReadsRoot(t *testing.T) { /* remote ID belongs to root */ }
```

- [ ] **Step 2: Run tests and verify they fail**

Run: `cd backend; go test ./internal/accountcenter ./internal/httpapi -run "YZCMTeamWallet|FounderTeamWallet|AuthoritativeAmount" -count=1`

Expected: FAIL because production still injects `UnavailableEnergyWallet`.

- [ ] **Step 3: Implement the adapter and reason codes**

Add `wallet_pending`, `wallet_binding_failed`, `wallet_unavailable`, `wallet_stale`, and `wallet_error`. A successful decimal amount updates the repository. A remote failure returns the saved amount with `Stale=true` only when a previous successful timestamp exists.

- [ ] **Step 4: Replace the production empty wallet**

Pass the constructed wallet through `RouterOptions` and use it in `registerAccountCenterEnergy`. Keep `UnavailableEnergyWallet` only as the nil/configuration fallback and in focused tests.

- [ ] **Step 5: Run energy and migration tests**

Run: `cd backend; go test ./internal/accountcenter ./internal/httpapi ./internal/storage -run "Energy|Wallet|Binding" -count=1`

Expected: PASS.

- [ ] **Step 6: Commit the wallet unit**

```powershell
git add backend/internal/accountcenter/yzcm_wallet.go backend/internal/accountcenter/yzcm_wallet_test.go backend/internal/httpapi/account_center_energy.go backend/internal/httpapi/account_center_energy_test.go backend/internal/httpapi/router.go backend/internal/app/app.go
git commit -m "feat(account): read real team balances from YZCM"
```

---

### Task 7: Manager UI and truthful balance states

**Files:**
- Modify: `frontend/src/user/pages/AccountRolePage.jsx`
- Modify: `frontend/src/user/pages/accountCenterEnergyShared.jsx`
- Modify: `frontend/src/shared/api/accountAdmin.js`
- Create: `frontend/src/user/pages/account-yzcm-binding.source.test.js`
- Modify: `frontend/src/user/pages/account-center-energy.production.browser.test.js`

**Interfaces:**
- Consumes: backend fields `yzcmBinding`, `createYZCMAccount`, and wallet reason codes.
- Produces: default-enabled manager checkbox and visible pending/active/failed/stale states.

- [ ] **Step 1: Write source and browser tests**

```js
test('manager creation defaults YZCM account creation on', () => {
  assert.match(source, /name="createYZCMAccount"/);
  assert.match(source, /initialValue=\{true\}/);
});

test('energy balance distinguishes pending binding from unavailable wallet', () => {
  assert.match(shared, /wallet_pending: '等待管理者登录开通 YZCM'/);
  assert.match(shared, /wallet_binding_failed/);
});
```

- [ ] **Step 2: Run tests and verify they fail**

Run: `cd frontend; node --test src/user/pages/account-yzcm-binding.source.test.js src/user/pages/account-center-energy.production.browser.test.js`

Expected: FAIL because the checkbox and reason copy are absent.

- [ ] **Step 3: Add manager form and status tags**

Show “同时创建 YZCM API 账号” only for manager creation and default it to on. Add a YZCM status column/tag for managers: “待开通”, “已绑定”, “同步失败”, or “已停用”. Do not show user IDs, root credentials, full remote errors, or passwords.

- [ ] **Step 4: Render truthful balance states**

Map pending and failed reason codes to specific Chinese text. A stale value must keep showing the numeric balance with “数据已过期 · 上次更新 …”; a never-successful query must not show a fake zero.

- [ ] **Step 5: Run frontend tests and build**

Run: `cd frontend; node --test src/user/pages/account-yzcm-binding.source.test.js src/user/pages/account-center-energy.production.browser.test.js`

Run: `cd frontend; npm run build`

Expected: tests PASS and Vite build succeeds.

- [ ] **Step 6: Commit the UI unit**

```powershell
git add frontend/src/user/pages/AccountRolePage.jsx frontend/src/user/pages/accountCenterEnergyShared.jsx frontend/src/shared/api/accountAdmin.js frontend/src/user/pages/account-yzcm-binding.source.test.js frontend/src/user/pages/account-center-energy.production.browser.test.js
git commit -m "feat(account): show manager YZCM binding status"
```

---

### Task 8: Local end-to-end acceptance

**Files:**
- Modify only if a discovered defect requires a focused fix: files already listed in Tasks 1–7.
- Record evidence: `docs/acceptance/2026-11-30-yzcm-manager-wallet-binding.md`

**Interfaces:**
- Consumes: complete Tasks 1–7.
- Produces: verified local 4001 runtime and a release-ready commit set; no remote push or production deployment.

- [ ] **Step 1: Run backend package and race-sensitive focused suites**

Run: `cd backend; go test ./internal/accountcenter ./internal/yzcmadmin ./internal/httpapi ./internal/storage -count=1`

Expected: PASS.

- [ ] **Step 2: Run frontend tests and production build**

Run: `cd frontend; node --test src/user/pages/account-yzcm-binding.source.test.js src/user/pages/account-center-energy.production.browser.test.js`

Run: `cd frontend; npm run build`

Expected: PASS.

- [ ] **Step 3: Build the embedded Go runtime**

Run: `powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\build-go-local.ps1`

Then inspect the owner of port 4001 with `Get-NetTCPConnection -LocalPort 4001 -State Listen` and start the new binary through `powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\start-local-go.ps1` only after the existing process is identified.

Expected: `/api/runtime-build-info` reports the new local commit SHA and serves the newly built user asset.

- [ ] **Step 4: Exercise one manager against a non-production YZCM fixture**

Create a manager, verify the same supplied password works through both client contracts, confirm the binding becomes active, and confirm the team balance matches that remote account only. Change the password and verify both systems accept the new password and reject the old one.

- [ ] **Step 5: Verify founder mapping without changing root credentials**

Confirm `choushiyiguai` resolves to the existing root user ID and reads the root wallet. Do not perform a root password change during ordinary acceptance.

- [ ] **Step 6: Write the acceptance record and commit it**

```powershell
git add docs/acceptance/2026-11-30-yzcm-manager-wallet-binding.md
git commit -m "test(account): verify manager YZCM wallet binding"
```

