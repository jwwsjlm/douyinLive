package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestCLIRequestArguments(t *testing.T) {
	for _, command := range []string{"video list", "user favorites", "video text", "video parse"} {
		req := cliRequest{Command: command, Data: json.RawMessage(`{"item_id":"9876543210123456789"}`), DryRun: true}
		got, err := req.arguments()
		want := append(strings.Fields(command), "--data", "-", "--dry-run")
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q arguments = %q, %v; want %q", command, got, err, want)
		}
	}
}

func TestCLIRouteGuards(t *testing.T) {
	for _, tc := range []struct {
		name, key, auth, body string
		want                  int
	}{
		{"requires bearer", "key", "", `{"command":"version"}`, 401},
		{"wrong bearer", "key", "Bearer wrong", `{"command":"version"}`, 401},
		{"anonymous logout requires target", "", "", `{"command":"auth logout"}`, 400},
		{"bearer logout requires target", "key", "Bearer key", `{"command":"auth logout"}`, 400},
		{"auth login requires bearer", "key", "", `{"command":"auth login"}`, 401},
		{"manual update requires bearer", "key", "", `{"command":"self update"}`, 401},
		{"login id required", "", "", `{"command":"auth login --complete"}`, 400},
		{"unexpected login id", "", "", `{"command":"video text","dry_run":true,"login_id":"A"}`, 400},
		{"poll rejects account selector", "", "", `{"command":"auth login --complete","login_id":"A","account_id":"B"}`, 400},
		{"update with preview", "", "", `{"command":"self update","dry_run":true}`, 400},
		{"update with custom source", "", "", `{"command":"self update","data":{"url":"other"}}`, 400},
		{"help with unknown topic", "", "", `{"command":"help","topic":"video unknown"}`, 400},
		{"help with duplicate topic", "", "", `{"command":"help auth","topic":"video list"}`, 400},
		{"unexpected topic", "", "", `{"command":"auth logout","topic":"video"}`, 400},
		{"account on help", "", "", `{"command":"help","account_id":"A"}`, 400},
		{"nonexistent comment command", "", "", `{"command":"comment reply","dry_run":true}`, 400},
		{"raw options on management", "", "", `{"command":"auth login","options":{"key_dir":"other"}}`, 400},
		{"unsupported option", "", "", `{"command":"video list","dry_run":true,"options":{"debug_unsafe":true}}`, 400},
		{"mixed input", "", "", `{"command":"video list","dry_run":true,"options":{},"data":{}}`, 400},
		{"duplicate shortcut", "", "", `{"command":"video list","dry_run":true,"options":{"count":1,"count":2}}`, 400},
		{"wrong shortcut type", "", "", `{"command":"video parse","dry_run":true,"options":{"video_id":1.5}}`, 400},
		{"wrong command option", "", "", `{"command":"user favorites","dry_run":true,"options":{"type":"video"}}`, 400},
		{"file operand", "key", "Bearer key", `{"command":"video text","data":"@file"}`, 400},
		{"unknown field", "key", "Bearer key", `{"command":"version","args":["--help"]}`, 400},
		{"duplicate command", "", "", `{"command":"version","command":"self update"}`, 400},
		{"duplicate account", "", "", `{"command":"auth logout","account_id":"A","account_id":"B"}`, 400},
		{"extra object", "key", "Bearer key", `{"command":"version"} {}`, 400},
		{"data on status", "key", "Bearer key", `{"command":"auth status","data":{}}`, 400},
		{"null dry run", "key", "Bearer key", `{"command":"video list","dry_run":null}`, 400},
		{"string dry run", "key", "Bearer key", `{"command":"video list","dry_run":"true"}`, 400},
		{"oversized", "key", "Bearer key", strings.Repeat(" ", 1<<20+1), 413},
		{"missing account", "key", "Bearer key", `{"command":"video list"}`, 400},
		{"duplicate fields", "", "", `{"command":"video text","dry_run":true,"data":{"item_id":"1","item_id":"2"}}`, 400},
		{"incomplete pagination", "", "", `{"command":"user favorites","dry_run":true,"data":{"Count":1}}`, 400},
		{"case-sensitive pagination", "", "", `{"command":"video list","dry_run":true,"data":{"count":1,"MaxTime":123}}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testAPIApp(t, tc.key)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/cli/run", strings.NewReader(tc.body))
			req.Header.Set("Authorization", tc.auth)
			w := httptest.NewRecorder()
			serveAPIRequest(app, w, req)
			if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" || decodeEnvelope(t, w).OK {
				t.Fatalf("status %d, body %s", w.Code, w.Body)
			}
		})
	}
}

func TestCLIKeylessBrowserWrites(t *testing.T) {
	app := testAPIApp(t, "")
	for _, command := range []string{"auth login", "auth login --complete", "auth logout", "self update"} {
		body := `{"command":"` + command + `"}`
		if command == "auth login --complete" {
			body = `{"command":"auth login --complete","login_id":"A"}`
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cli/run", strings.NewReader(body))
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		w := httptest.NewRecorder()
		serveAPIRequest(app, w, req)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "cross_origin_denied") {
			t.Fatalf("%s: %d %s", command, w.Code, w.Body)
		}
	}
}

func TestCLIDryRunDefaults(t *testing.T) {
	for _, tc := range []struct {
		body    string
		preview bool
	}{
		{`{"command":"video list"}`, false},
		{`{"command":"video list","dry_run":false}`, false},
		{`{"command":"video list","dry_run":true}`, true},
	} {
		var q cliRequest
		if err := json.Unmarshal([]byte(tc.body), &q); err != nil {
			t.Fatal(err)
		}
		args, err := q.arguments()
		if err != nil || slices.Contains(args, "--dry-run") != tc.preview {
			t.Errorf("%s: arguments %q, error %v", tc.body, args, err)
		}
	}
}

type cliWriteRecorder struct {
	*httptest.ResponseRecorder
	slots    chan struct{}
	unlocked bool
}

func (w *cliWriteRecorder) WriteHeader(status int) {
	w.unlocked = len(w.slots) == 0
	w.ResponseRecorder.WriteHeader(status)
}

func TestCLIUnlocksBeforeWritingResponse(t *testing.T) {
	app := testAPIApp(t, "key")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"command":"version"}`))
	req.Header.Set("Authorization", "Bearer key")
	w := &cliWriteRecorder{ResponseRecorder: httptest.NewRecorder(), slots: app.cli.slots}
	serveAPIRequest(app, w, req)
	result := decodeEnvelope(t, w.ResponseRecorder)
	if !result.OK && (result.Error == nil || result.Error.Code != "cli_unavailable") {
		t.Fatalf("unexpected CLI response: %s", w.Body)
	}
	if !w.unlocked {
		t.Fatal("response started while the CLI lock was held")
	}
}

func TestCLIResult(t *testing.T) {
	app := testAPIApp(t, "key")
	failed := errors.New("exit status 1")
	loginHint := cliAuthSuggestion("请通过 POST /api/v1/cli/logins 扫码授权")
	for _, tc := range []struct {
		command, output string
		err             error
		status          int
		contains        string
	}{
		{"--version", "douyin-open-cli version 1.0.12\n", nil, 200, `"version":"1.0.12"`},
		{"help", "Usage:\n  douyin-open-cli auth login [flags]\n", nil, 200, `"help":"Usage:\n`},
		{"help", "PRIVATE", failed, 502, "cli_failed"},
		{"help", `{"ok":true,"data":"PRIVATE"}`, nil, 502, "cli_failed"},
		{"video", "", syscall.E2BIG, 400, "invalid_cli_arguments"},
		{"video list", `{"ok":true,"data":{"id":9007199254740993}}`, nil, 200, `"id":9007199254740993`},
		{"video list", `{"ok":false,"error":{"code":"AUTH_REQUIRED","details":"PRIVATE"}}`, failed, 409, loginHint},
		{"video list", `{"ok":false,"error":{"code":"AUTH_DEVICE_UNAVAILABLE"}}`, failed, 502, "cli_device_unavailable"},
		{"video list", `{"ok":false,"error":{"code":"AUTH_REFRESH_FAILED"}}`, failed, 502, "cli_refresh_failed"},
		{"video list", `{"ok":false,"error":{"code":"INVALID_ARGUMENT","message":"PRIVATE"}}`, failed, 400, "invalid_cli_arguments"},
		{"video list", `{"ok":true,"data":"PRIVATE"}`, failed, 502, "cli_failed"},
		{"video list", "malformed PRIVATE", nil, 502, "cli_failed"},
	} {
		w := httptest.NewRecorder()
		data, err := parseCLIResult(tc.command, []byte(tc.output), tc.err)
		app.writeCLI(w, nil, "test-id", 200, data, err)
		body := w.Body.String()
		if w.Code != tc.status || !strings.Contains(body, tc.contains) || strings.Contains(body, "PRIVATE") {
			t.Errorf("command %q: status %d, body %s", tc.command, w.Code, body)
		}
	}
}
