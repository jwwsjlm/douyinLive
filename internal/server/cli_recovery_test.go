package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func (g *testGateway) enroll(t *testing.T, id string) *cliAccount {
	t.Helper()
	login := g.begin(t, "")
	g.scan(t, login, id)
	g.want(t, "POST", "logins/"+login.LoginID+"/complete", "", 200)
	account, err := g.cli.account(id)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func (g *testGateway) restart(t *testing.T) *testGateway {
	t.Helper()
	if err := g.Shutdown(); err != nil {
		t.Fatal(err)
	}
	next := newTestGateway(t, g.config.API.Key)
	next.cli.root, next.cli.binary = g.cli.root, g.cli.binary
	return next
}

func TestCLIProtectsAccountsWithoutIndex(t *testing.T) {
	g := newTestGateway(t, "")
	index := filepath.Join(g.cli.root, "accounts.json")
	g.want(t, "GET", "accounts", "", 200)
	if b, err := os.ReadFile(index); err != nil || string(b) != "{}\n" {
		t.Fatalf("initial index %q, %v", b, err)
	}
	a, b := g.enroll(t, "A"), g.enroll(t, "B")
	g = g.restart(t)
	backup := filepath.Join(t.TempDir(), "saved.json")
	if err := os.Rename(index, backup); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code := g.want(t, "GET", "accounts", "", 503); string(code) != "cli_store_recovery_required" {
			t.Fatal(string(code))
		}
	}
	if _, err := os.Stat(index); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing index was overwritten: %v", err)
	}
	for _, account := range []*cliAccount{a, b} {
		data, err := os.ReadFile(filepath.Join(g.cli.slotDir(account.Slot), "auth", "test-identity"))
		if err != nil || string(data) != account.AccountID {
			t.Fatalf("lost credentials for %s: %v", account.AccountID, err)
		}
	}
	if err := os.Rename(backup, index); err != nil {
		t.Fatal(err)
	}
	g.want(t, "GET", "accounts/A/status", "", 200)
	g.want(t, "GET", "accounts/B/status", "", 200)
}

func TestCLIMissingSlotIsolated(t *testing.T) {
	for _, repair := range []string{"delete", "reauthorize"} {
		t.Run(repair, func(t *testing.T) {
			g := newTestGateway(t, "")
			a := g.enroll(t, "A")
			g.enroll(t, "B")
			g = g.restart(t)
			if err := os.Rename(g.cli.slotDir(a.Slot), filepath.Join(t.TempDir(), "offline")); err != nil {
				t.Fatal(err)
			}
			raw := g.want(t, "GET", "accounts", "", 200)
			var list struct{ Accounts []cliAccountInfo }
			if err := json.Unmarshal(raw, &list); err != nil || len(list.Accounts) != 2 || list.Accounts[0].Status != "storage_unavailable" {
				t.Fatalf("damaged account missing from list: %s, %v", raw, err)
			}
			if code := g.want(t, "GET", "accounts/A/status", "", 503); string(code) != "cli_account_storage_unavailable" {
				t.Fatal(string(code))
			}
			g.want(t, "GET", "accounts/B/status", "", 200)
			if repair == "delete" {
				g.want(t, "DELETE", "accounts/A", "", 200)
				g.want(t, "GET", "accounts/A/status", "", 404)
			} else {
				l := g.begin(t, "A")
				g.scan(t, l, "A")
				g.want(t, "POST", "logins/"+l.LoginID+"/complete", "", 200)
				g.want(t, "GET", "accounts/A/status", "", 200)
			}
			g.want(t, "GET", "accounts/B/status", "", 200)
		})
	}
}

func TestCLIPartialRestoreKeepsRecoverableCredentials(t *testing.T) {
	g := newTestGateway(t, "")
	a := g.enroll(t, "A")
	previous, moved := rand.Text(), rand.Text()
	if err := os.Mkdir(g.cli.slotDir(previous), 0700); err != nil {
		t.Fatal(err)
	}
	a.RetiredSlots = []string{previous}
	if err := g.cli.saveLocked(); err != nil {
		t.Fatal(err)
	}
	g = g.restart(t)
	if err := os.Rename(g.cli.slotDir(a.Slot), g.cli.slotDir(moved)); err != nil {
		t.Fatal(err)
	}
	g.want(t, "GET", "accounts", "", 200)
	for _, slot := range []string{previous, moved} {
		if _, err := os.Stat(g.cli.slotDir(slot)); err != nil {
			t.Fatalf("partial restore lost recoverable slot: %v", err)
		}
	}
	v := g.begin(t, "A")
	g.scan(t, v, "A")
	g.want(t, "POST", "logins/"+v.LoginID+"/complete", "", 200)
	g.want(t, "GET", "accounts/A/status", "", 200)
	if _, err := os.Stat(g.cli.slotDir(previous)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old indexed slot survived successful recovery: %v", err)
	}
}

func TestCLIPinLivesBesideExecutable(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.cli.mu.Lock()
	pin := g.cli.logins[v.LoginID].pin
	g.cli.mu.Unlock()
	if pin.token == "" || filepath.Dir(pin.path) != filepath.Dir(g.cli.binary) {
		t.Fatalf("expected a private executable beside the installed CLI, got %q", pin.path)
	}
	if entries, err := os.ReadDir(filepath.Join(g.cli.root, "pins", pin.token)); err != nil || len(entries) != 0 {
		t.Fatalf("account volume contains an executable: %v %v", entries, err)
	}
	g.scan(t, v, "A")
	g.want(t, "POST", "logins/"+v.LoginID+"/complete", "", 200)
	if _, err := os.Stat(pin.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("login left its executable behind: %v", err)
	}
}

func TestCLICheckedAtSurvivesRestartAndSaveFailure(t *testing.T) {
	g := newTestGateway(t, "")
	a := g.enroll(t, "A")
	// An unchanged credential status must still commit the newer check time.
	a.CheckedAt = time.Unix(100, 0).UTC()
	if err := g.cli.saveLocked(); err != nil {
		t.Fatal(err)
	}
	g.want(t, "GET", "accounts/A/status", "", 200)
	last := a.cliAccountInfo
	if !last.CheckedAt.After(time.Unix(100, 0)) {
		t.Fatal("check time did not advance")
	}
	g = g.restart(t)
	a, err := g.cli.account("A")
	if err != nil || a.cliAccountInfo != last {
		t.Fatalf("lost last check: %+v, %v", a, err)
	}
	index := filepath.Join(g.cli.root, "accounts.json")
	if err := os.Rename(index, index+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(index, 0700); err != nil {
		t.Fatal(err)
	}
	g.cli.run = func(context.Context, string, []string, json.RawMessage, string) ([]byte, error) {
		return []byte(`{"ok":true,"data":{"open_id":"A","logged_in":true,"credential_status":"changed"}}`), nil
	}
	g.want(t, "GET", "accounts/A/status", "", 503)
	if a.cliAccountInfo != last {
		t.Fatalf("failed save changed in-memory status: %+v", a.cliAccountInfo)
	}
}

func TestCLILogoutRecoversLostCLIResult(t *testing.T) {
	g := newTestGateway(t, "")
	g.enroll(t, "A")
	g.cli.run = func(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
		raw, err := g.fakeRun(ctx, path, args, input, dir)
		if slices.Contains(args, "logout") && err == nil {
			return nil, errors.New("interrupted after removing credentials")
		}
		return raw, err
	}
	g.want(t, "DELETE", "accounts/A", "", 502)
	g = g.restart(t)
	g.want(t, "DELETE", "accounts/A", "", 200)
	g.want(t, "GET", "accounts/A/status", "", 404)
}

func TestCLIConfirmedBeforeQRExpiry(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.scan(t, v, "A")
	var qrDeadline time.Time
	failedOnce := false
	g.cli.run = func(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
		raw, err := g.fakeRun(ctx, path, args, input, dir)
		if slices.Contains(args, "--complete") {
			qrDeadline = time.Now().Add(30 * time.Millisecond)
			g.cli.mu.Lock()
			l := g.cli.logins[v.LoginID]
			l.expires = qrDeadline
			g.cli.armLoginTimerLocked(l)
			g.cli.mu.Unlock()
		}
		if slices.Contains(args, "status") && !failedOnce {
			failedOnce = true
			time.Sleep(time.Until(qrDeadline))
			return nil, errors.New("identity service temporarily unavailable")
		}
		return raw, err
	}
	path := "logins/" + v.LoginID + "/complete"
	g.want(t, "POST", path, "", 502)
	g.want(t, "GET", "logins/"+v.LoginID+"/qr.png", "", 410)
	g.cli.mu.Lock()
	g.cli.logins[v.LoginID].next = time.Time{}
	g.cli.mu.Unlock()
	g.want(t, "POST", path, "", 200)
	g.want(t, "GET", "accounts/A/status", "", 200)
	if g.completions.Load() != 1 {
		t.Fatal("a consumed QR was submitted twice")
	}
}

func TestCLIStartWithoutUserConfigDir(t *testing.T) {
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA"} {
		t.Setenv(name, "")
	}
	app, err := NewApp(t.Context(), &Config{Port: "1088"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })
	if res := performAPIRequest(t, app, "GET", "/health", ""); res.Code != 200 {
		t.Fatal(res.Code)
	}
	if _, err := os.UserConfigDir(); err != nil {
		if res := performAPIRequest(t, app, "GET", "/api/v1/cli/accounts", ""); res.Code != 503 {
			t.Fatalf("account storage status %d", res.Code)
		}
	}
}

func TestCLIUpdateUsesBoundedQueryQueue(t *testing.T) {
	g := newTestGateway(t, "")
	// One executing query keeps the updater waiting for its last slot.
	held, err := g.cli.acquire(t.Context(), nil, g.cli.slots)
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		resume, err := g.cli.pauseExecutions(ctx)
		if err == nil {
			resume()
		}
		done <- err
	}()
	for deadline := time.Now().Add(time.Second); len(g.cli.slots) < cap(g.cli.slots); {
		if time.Now().After(deadline) {
			t.Fatal("updater did not reserve available slots")
		}
		time.Sleep(time.Millisecond)
	}
	if code := g.want(t, "POST", "run", `{"command":"version"}`, 503); string(code) != "cli_busy" || g.metrics.cliBusy.Load() != 1 || g.metrics.cliRunCount.Load() != 0 {
		t.Fatal("query failed outside the bounded execution queue", string(code))
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || len(g.cli.slots) != 1 {
		t.Fatalf("cancelled updater kept execution slots: %v", err)
	}
	g.want(t, "POST", "run", `{"command":"version"}`, 200)
}
