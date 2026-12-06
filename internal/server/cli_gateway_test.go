package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testGateway struct {
	*App
	mux         http.Handler
	qr          []byte
	completions atomic.Int32
}

func newTestGateway(t *testing.T, key string) *testGateway {
	t.Helper()
	app := testAPIApp(t, key)
	mux, err := app.buildHTTPMux()
	if err != nil {
		t.Fatal(err)
	}
	g := &testGateway{App: app, mux: mux}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	g.qr = buf.Bytes()
	g.cli.binary = filepath.Join(t.TempDir(), "douyin-open-cli")
	if err := os.WriteFile(g.cli.binary, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	g.cli.run = g.fakeRun
	return g
}

func (g *testGateway) fakeRun(_ context.Context, binary string, args []string, input json.RawMessage, dir string) ([]byte, error) {
	key := filepath.Join(dir, "auth", "test-identity")
	openID, err := os.ReadFile(key)
	var data any
	switch strings.Join(args, " ") {
	case "auth login --begin", "auth login --begin --force", "auth login --complete":
		ver, err := os.ReadFile(binary)
		if err != nil {
			return nil, err
		}
		if args[2] == "--begin" {
			if err := os.WriteFile(filepath.Join(dir, "begin-version"), ver, 0600); err != nil {
				return nil, err
			}
		} else {
			g.completions.Add(1)
			begin, err := os.ReadFile(filepath.Join(dir, "begin-version"))
			if err != nil || !bytes.Equal(ver, begin) {
				return nil, errors.New("login changed binary")
			}
		}
		if len(openID) > 0 {
			data = map[string]any{"status": "success"}
			break
		}
		path := filepath.Join(dir, "tmp", "qr.png")
		if err := os.WriteFile(path, g.qr, 0600); err != nil {
			return nil, err
		}
		data = map[string]any{"status": "pending", "qr_image_path": path, "expires_at": time.Now().Add(time.Minute), "retry_after_seconds": 2}
	case "auth status":
		status := "valid"
		if errors.Is(err, os.ErrNotExist) {
			status = "missing"
		}
		data = map[string]any{"open_id": string(openID), "logged_in": err == nil, "credential_status": status, "access_token": "private-test-field"}
	case "auth logout":
		if err := os.Remove(key); err != nil {
			return nil, err
		}
		data = map[string]any{"logged_in": false}
	case "--version":
		return []byte("douyin-open-cli version 1.0.12"), nil
	case "self update --check":
		return []byte(`{"ok":true,"data":{"current_version":"1.0.12","latest_version":"1.0.12","update_available":false,"updated":false}}`), nil
	default:
		data = map[string]any{"id": string(openID), "input": input}
	}
	return json.Marshal(map[string]any{"ok": true, "data": data})
}

func TestUnifiedCLICommands(t *testing.T) {
	for _, key := range []string{"", "shared"} {
		g := newTestGateway(t, key)
		for _, command := range []string{"auth login", "auth login --no-wait", "auth login --begin", "auth login --force"} {
			var login cliLoginView
			raw := g.want(t, "POST", "run", `{"command":"`+command+`"}`, 202)
			if err := json.Unmarshal(raw, &login); err != nil || login.LoginID == "" || login.QRDataURL == "" {
				t.Fatalf("begin %s: %s", command, raw)
			}
			if rec := g.request(t.Context(), "GET", login.QRURL, "", key); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), g.qr) {
				t.Fatal("standalone QR route did not recognize the login")
			}
			body := `{"command":"auth login --complete","login_id":"` + login.LoginID + `"}`
			g.want(t, "POST", "run", body, 202)
			g.scan(t, login, "A")
			if raw := g.want(t, "POST", "run", body, 200); !bytes.Contains(raw, []byte(`"account_id":"A"`)) {
				t.Fatal(string(raw))
			}
			g.want(t, "GET", "accounts/A/status", "", 200)
			g.want(t, "POST", "run", `{"command":"auth logout","account_id":"A"}`, 200)
			g.want(t, "GET", "accounts/A/status", "", 404)
		}
		for _, command := range []string{"self update --check", "self update"} {
			raw := g.want(t, "POST", "run", `{"command":"`+command+`"}`, 200)
			var result cliUpdateState
			if err := json.Unmarshal(raw, &result); err != nil || result.Current != "1.0.12" || result.Updated || result.Available == nil || *result.Available {
				t.Fatal(string(raw))
			}
		}
	}
}

func TestCLIManualAndScheduledUpdateShareOneCheck(t *testing.T) {
	g := newTestGateway(t, "")
	start, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	g.cli.run = func(ctx context.Context, _ string, args []string, _ json.RawMessage, _ string) ([]byte, error) {
		if strings.Join(args, " ") != "self update --check" {
			return nil, errors.New("unexpected update subprocess")
		}
		if calls.Add(1) == 1 {
			close(start)
		}
		select {
		case <-release:
			return []byte(`{"ok":true,"data":{"current_version":"1.0.12","latest_version":"1.0.12","update_available":false}}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watcherDone := make(chan struct{})
	go func() { defer close(watcherDone); g.watchCLIUpdates(ctx) }()
	<-start
	manual := make(chan *httptest.ResponseRecorder, 1)
	go func() { manual <- g.request(t.Context(), "POST", "/api/v1/cli/run", `{"command":"self update"}`, "") }()
	deadline := time.Now().Add(2 * time.Second)
	for g.metrics.cliMerged.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-watcherDone
	close(release)
	rec := <-manual
	if rec.Code != 200 || calls.Load() != 1 || !strings.Contains(rec.Body.String(), `"updated":false`) {
		t.Fatalf("manual update after watcher shutdown: %d, calls=%d, %s", rec.Code, calls.Load(), rec.Body)
	}
}

func (g *testGateway) request(ctx context.Context, method, path, body, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, req)
	return rec
}

func (g *testGateway) want(t *testing.T, method, path, body string, status int) json.RawMessage {
	t.Helper()
	rec := g.request(t.Context(), method, "/api/v1/cli/"+path, body, g.config.API.Key)
	if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "private-test-field") || strings.Contains(rec.Body.String(), "qr_image_path") {
		t.Fatalf("%s %s got %d %s", method, path, rec.Code, rec.Body)
	}
	var envelope struct {
		Data  json.RawMessage
		Error *apiError
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if status >= 400 {
		if envelope.Error == nil {
			t.Fatal("missing error")
		}
		return json.RawMessage(envelope.Error.Code)
	}
	return envelope.Data
}

func (g *testGateway) begin(t *testing.T, expected string) cliLoginView {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"account_id": expected})
	raw := g.want(t, "POST", "logins", string(body), 202)
	var view cliLoginView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	img, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(view.QRDataURL, "data:image/png;base64,"))
	rec := g.request(t.Context(), "GET", view.QRURL, "", g.config.API.Key)
	if err != nil || !bytes.Equal(img, g.qr) || !bytes.Equal(img, rec.Body.Bytes()) || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cache-Control") != "no-store" || view.RetryAfter < 1 {
		t.Fatal("QR formats or expiry metadata differ")
	}
	return view
}

func (g *testGateway) scan(t *testing.T, view cliLoginView, openID string) {
	t.Helper()
	g.cli.mu.Lock()
	defer g.cli.mu.Unlock()
	l := g.cli.logins[view.LoginID]
	l.next = time.Time{}
	if err := os.WriteFile(filepath.Join(g.cli.slotDir(l.slot), "auth", "test-identity"), []byte(openID), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCLILoginLifecycle(t *testing.T) {
	for _, key := range []string{"", "shared"} {
		t.Run(map[bool]string{true: "anonymous", false: "bearer"}[key == ""], func(t *testing.T) {
			g := newTestGateway(t, key)
			a, b := g.begin(t, ""), g.begin(t, "")
			complete := func(v cliLoginView) string { return "logins/" + v.LoginID + "/complete" }
			if key != "" {
				for _, p := range []struct{ method, path string }{{"POST", "/api/v1/cli/logins"}, {"GET", a.QRURL}, {"POST", "/api/v1/cli/" + complete(a)}, {"GET", "/api/v1/cli/accounts"}, {"GET", "/api/v1/cli/accounts/A/status"}, {"DELETE", "/api/v1/cli/accounts/A"}} {
					if rec := g.request(t.Context(), p.method, p.path, "", ""); rec.Code != 401 {
						t.Fatalf("unprotected %s", p.path)
					}
				}
			}
			g.want(t, "POST", complete(a), "", 202)
			if g.completions.Load() != 0 {
				t.Fatal("early poll spawned CLI")
			}
			// Simulate the updater's final atomic replacement while two QR codes are outstanding.
			next := g.cli.binary + ".next"
			if err := os.WriteFile(next, []byte("new"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, g.cli.binary); err != nil {
				t.Fatal(err)
			}
			for i, v := range []cliLoginView{a, b} {
				id := []string{"A", "B"}[i]
				g.scan(t, v, id)
				for range 2 {
					raw := g.want(t, "POST", complete(v), "", 200)
					if !strings.Contains(string(raw), `"account_id":"`+id+`"`) {
						t.Fatal(string(raw))
					}
				}
				g.want(t, "GET", strings.TrimPrefix(v.QRURL, "/api/v1/cli/"), "", 410)
			}
			if g.completions.Load() != 2 {
				t.Fatal("complete was not idempotent")
			}
			before := g.want(t, "GET", "accounts?offset=1&limit=1", "", 200)
			if !strings.Contains(string(before), `"total":2`) || strings.Contains(string(before), `"slot"`) || !strings.Contains(string(before), `"account_id":"B"`) {
				t.Fatal(string(before))
			}
			wrong := g.begin(t, "A")
			g.scan(t, wrong, "B")
			if code := g.want(t, "POST", complete(wrong), "", 409); string(code) != "cli_identity_mismatch" {
				t.Fatal(string(code))
			}
			again := g.begin(t, "A")
			g.scan(t, again, "A")
			g.want(t, "POST", complete(again), "", 200)
			g.want(t, "POST", complete(a), "", 410)
			for _, cmd := range []string{"auth status", "video list", "user favorites", "video text", "video parse"} {
				raw := g.want(t, "POST", "run", `{"account_id":"B","command":"`+cmd+`"}`, 200)
				if !strings.Contains(string(raw), `"B"`) {
					t.Fatal(cmd, string(raw))
				}
			}
			other := newTestGateway(t, key)
			other.cli.root = g.cli.root
			other.want(t, "GET", "accounts", "", 503)
			if err := g.Shutdown(); err != nil {
				t.Fatal(err)
			}
			other.want(t, "GET", "accounts/A/status", "", 200)
			pending := other.begin(t, "A")
			other.want(t, "DELETE", "accounts/A", "", 200)
			other.want(t, "GET", "accounts/A/status", "", 404)
			other.want(t, "POST", complete(pending), "", 410)
			other.want(t, "GET", "accounts/B/status", "", 200)
			other.want(t, "DELETE", "accounts/B", "", 200)
			entries, err := os.ReadDir(filepath.Join(other.cli.root, "slots"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("slot cleanup %v %v", entries, err)
			}
		})
	}
}

func TestCLIExpiredQRAndInvalidImages(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.cli.mu.Lock()
	l := g.cli.logins[v.LoginID]
	l.expires = time.Now().Add(-time.Second)
	g.cli.armLoginTimerLocked(l)
	g.cli.mu.Unlock()
	g.want(t, "POST", "logins/"+v.LoginID+"/complete", "", 410)
	g.want(t, "GET", strings.TrimPrefix(v.QRURL, "/api/v1/cli/"), "", 410)
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "qr.png")
	if err := os.WriteFile(outside, g.qr, 0600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "invalid.png")
	if err := os.WriteFile(bad, g.qr[:len(g.qr)/2], 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, bad} {
		if _, err := readLoginPNG(dir, path); err == nil {
			t.Fatal("invalid QR accepted")
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.png")); err == nil {
		if _, err := readLoginPNG(dir, filepath.Join(dir, "link.png")); err == nil {
			t.Fatal("symlink escaped QR root")
		}
	}
}

func TestCLIPollOverlapAndInterruptedLogout(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.scan(t, v, "A")
	complete := "logins/" + v.LoginID + "/complete"
	start, release := make(chan struct{}), make(chan struct{})
	g.cli.run = func(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
		if slices.Contains(args, "--complete") {
			close(start)
			<-release
		}
		if slices.Contains(args, "logout") {
			return nil, errors.New("interrupted")
		}
		return g.fakeRun(ctx, path, args, input, dir)
	}
	done := make(chan int, 1)
	go func() { done <- g.request(t.Context(), "POST", "/api/v1/cli/"+complete, "", "").Code }()
	<-start
	g.want(t, "POST", complete, "", 202)
	close(release)
	if <-done != 200 || g.completions.Load() != 1 {
		t.Fatal("simultaneous polls ran multiple completions")
	}
	g.want(t, "DELETE", "accounts/A", "", 502)
	g.want(t, "GET", "accounts/A/status", "", 409)
	g.Shutdown()
	other := newTestGateway(t, "")
	other.cli.root = g.cli.root
	if code := other.want(t, "POST", "run", `{"command":"video list","account_id":"A"}`, 409); string(code) != "cli_logout_pending" {
		t.Fatal(string(code))
	}
	other.want(t, "DELETE", "accounts/A", "", 200)
	other.want(t, "GET", "accounts/A/status", "", 404)
}

func TestCLIBeginAlreadyAuthorized(t *testing.T) {
	g := newTestGateway(t, "")
	g.cli.run = func(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
		if slices.Contains(args, "--begin") {
			if err := os.WriteFile(filepath.Join(dir, "auth", "test-identity"), []byte("existing"), 0600); err != nil {
				return nil, err
			}
		}
		return g.fakeRun(ctx, path, args, input, dir)
	}
	raw := g.want(t, "POST", "logins", "{}", 200)
	var login cliLoginView
	if err := json.Unmarshal(raw, &login); err != nil || login.AccountID != "existing" || login.QRDataURL != "" || login.QRURL != "" {
		t.Fatalf("unexpected direct login %s", raw)
	}
}

func TestCLIMergedQueryCancellationAndGeneration(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.scan(t, v, "A")
	g.want(t, "POST", "logins/"+v.LoginID+"/complete", "", 200)
	start, release := make(chan struct{}), make(chan struct{})
	var executions atomic.Int32
	g.cli.run = func(ctx context.Context, _ string, _ []string, input json.RawMessage, _ string) ([]byte, error) {
		if executions.Add(1) == 1 {
			close(start)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return []byte(`{"ok":true,"data":` + string(input) + `}`), nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	body1 := `{"command":"video list","account_id":"A","data":{"MaxTime":9007199254740993,"Count":1}}`
	body2 := `{"command":"video list","account_id":"A","data":{"Count":1,"MaxTime":9007199254740993}}`
	first, second := make(chan int, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- g.request(ctx, "POST", "/api/v1/cli/run", body1, "").Code }()
	<-start
	go func() { second <- g.request(t.Context(), "POST", "/api/v1/cli/run", body2, "") }()
	deadline := time.Now().Add(2 * time.Second)
	for g.metrics.cliMerged.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(release)
	response := <-second
	<-first
	if response.Code != 200 || !strings.Contains(response.Body.String(), "9007199254740993") || executions.Load() != 1 {
		t.Fatalf("merge %d %s, runs %d", response.Code, response.Body, executions.Load())
	}
	g.want(t, "POST", "run", body1, 200)
	if executions.Load() != 2 {
		t.Fatal("query cached after completion")
	}
}

func TestCLIQueueLimitAndTimeout(t *testing.T) {
	g := newTestGateway(t, "")
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for range cliMaxQueue {
		wg.Go(func() { _ = g.cli.execute(ctx, gate, func(context.Context) error { return nil }) })
	}
	end := time.Now().Add(time.Second)
	for len(g.cli.queue) != cliMaxQueue && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	if len(g.cli.queue) != cliMaxQueue || len(g.cli.slots) != 0 {
		t.Fatal("account waiters held global slots")
	}
	if err := g.cli.execute(t.Context(), gate, func(context.Context) error { return nil }); !errors.Is(err, errCLIBusy) {
		t.Fatal(err)
	}
	g.want(t, "POST", "run", `{"command":"version"}`, 200)
	for range cap(g.cli.slots) {
		g.cli.slots <- struct{}{}
	}
	busy := g.request(t.Context(), "POST", "/api/v1/cli/run", `{"command":"version"}`, "")
	for range cap(g.cli.slots) {
		<-g.cli.slots
	}
	if busy.Code != 503 || busy.Header().Get("Retry-After") == "" || !strings.Contains(busy.Body.String(), `"cli_busy"`) {
		t.Fatalf("overloaded HTTP response %d %s", busy.Code, busy.Body)
	}
	cancel()
	wg.Wait()
	start := time.Now()
	err := g.cli.execute(t.Context(), gate, func(context.Context) error { return nil })
	if !errors.Is(err, errCLIBusy) || time.Since(start) < cliQueueTimeout || len(g.cli.queue) != 0 {
		t.Fatal("queue timeout", err)
	}
}

func TestCLIQueuedQueryCannotUseRemovedCredentials(t *testing.T) {
	g := newTestGateway(t, "")
	v := g.begin(t, "")
	g.scan(t, v, "A")
	g.want(t, "POST", "logins/"+v.LoginID+"/complete", "", 200)
	start, release := make(chan struct{}), make(chan struct{})
	g.cli.run = func(ctx context.Context, path string, args []string, input json.RawMessage, dir string) ([]byte, error) {
		if !slices.Contains(args, "logout") {
			t.Error("queued query reached the removed account")
			return nil, errors.New("invalid binding")
		}
		close(start)
		<-release
		return g.fakeRun(ctx, path, args, input, dir)
	}
	logout, query := make(chan int, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { logout <- g.request(t.Context(), "DELETE", "/api/v1/cli/accounts/A", "", "").Code }()
	<-start
	go func() {
		query <- g.request(t.Context(), "POST", "/api/v1/cli/run", `{"account_id":"A","command":"video list"}`, "")
	}()
	end := time.Now().Add(time.Second)
	for len(g.cli.queue) == 0 && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	close(release)
	rec := <-query
	if <-logout != 200 || rec.Code != 409 || !strings.Contains(rec.Body.String(), `"cli_account_changed"`) {
		t.Fatalf("stale query %d %s", rec.Code, rec.Body)
	}
}

func TestCLIGatewayLoad(t *testing.T) {
	g := newTestGateway(t, "")
	if err := g.cli.openStore(); err != nil {
		t.Fatal(err)
	}
	g.cli.mu.Lock()
	for i := range 300 {
		id := fmt.Sprintf("test-%03d", i)
		slot := rand.Text()
		if err := os.Mkdir(g.cli.slotDir(slot), 0700); err != nil {
			t.Fatal(err)
		}
		g.cli.accounts[id] = &cliAccount{cliAccountInfo: cliAccountInfo{AccountID: id, Status: "valid"}, Slot: slot, gate: make(chan struct{}, 1)}
	}
	g.cli.mu.Unlock()
	var lock sync.Mutex
	active := map[string]int{}
	var running, peak, perAccount, executed int
	g.cli.run = func(ctx context.Context, _ string, _ []string, _ json.RawMessage, dir string) ([]byte, error) {
		lock.Lock()
		running++
		executed++
		active[dir]++
		peak = max(peak, running)
		perAccount = max(perAccount, active[dir])
		lock.Unlock()
		defer func() { lock.Lock(); running--; active[dir]--; lock.Unlock() }()
		select {
		case <-time.After(25 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []byte(`{"ok":true,"data":{"items":[]}}`), nil
	}
	server := httptest.NewServer(g.mux)
	defer server.Close()
	client := server.Client()
	for _, scenario := range []string{"cross-account", "hot-account", "identical"} {
		var durations [30]time.Duration
		var wg sync.WaitGroup
		enter := make(chan struct{})
		start := time.Now()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		prior := executed
		for i := range 30 {
			wg.Go(func() {
				account, param := i*10, i
				if scenario != "cross-account" {
					account = 0
				}
				if scenario == "identical" {
					param = 0
				}
				body := fmt.Sprintf(`{"command":"video list","account_id":"test-%03d","data":{"Count":1,"MaxTime":%d}}`, account, param+1)
				<-enter
				begin := time.Now()
				resp, err := client.Post(server.URL+"/api/v1/cli/run", "application/json", strings.NewReader(body))
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error(resp.StatusCode)
				}
				durations[i] = time.Since(begin)
			})
		}
		close(enter)
		wg.Wait()
		runtime.ReadMemStats(&after)
		slices.Sort(durations[:])
		elapsed := time.Since(start)
		t.Logf("300 accounts, %s: requests=30 runs=%d %.1f req/s P95=%s Go heap=%d KiB allocated=%d KiB rejected=%d", scenario, executed-prior, 30/elapsed.Seconds(), durations[28].Round(time.Millisecond), after.HeapAlloc/1024, (after.TotalAlloc-before.TotalAlloc)/1024, g.metrics.cliBusy.Load())
		if scenario == "identical" && executed-prior != 1 {
			t.Fatal("identical queries did not merge", executed-prior)
		}
	}
	if peak != defaultCLIConcurrency || perAccount != 1 {
		t.Fatalf("concurrency total %d per account %d", peak, perAccount)
	}
}
