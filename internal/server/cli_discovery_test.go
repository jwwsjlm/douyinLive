package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCLIHelpChildren(t *testing.T) {
	const header = "Usage:\r\n  douyin-open-cli comment [command]\r\n\r\nAvailable Commands:\r\n"
	body := header + "  list     List comments\r\n           across pages\r\n  reply    Reply to a comment\r\n\r\nFlags:\r\n  -h, --help"
	children, err := cliHelpChildren(body, "comment")
	if err != nil || !slices.Equal(children, []string{"comment list", "comment reply"}) {
		t.Fatalf("children = %q, %v", children, err)
	}
	for _, bad := range []string{
		"Unknown help topic\nUsage:\n  douyin-open-cli\n\nAvailable Commands:\n  comment",
		header, header + "  --force   flag", header + "  ../other", header + "  list\n  list",
		"unstructured output", "Usage:\n  douyin-open-cli comment [command]\n",
	} {
		if _, err := cliHelpChildren(bad, "comment"); err == nil {
			t.Errorf("accepted malformed help %q", bad)
		}
	}
	for _, topic := range []string{"comment --help", "comment  list", "comment\nlist", strings.Repeat("a ", maxCLITopicDepth) + "a"} {
		if validCLITopicPath(topic) {
			t.Errorf("accepted topic %q", topic)
		}
	}
}

// Use the public endpoint so version, command lists, authentication and cache headers are tested together.
func readyCLICatalog(t *testing.T, app *App) (cliCommandCatalog, string) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		r := httptest.NewRequest("GET", "/api/v1/capabilities", nil)
		if key := app.config.API.Key; key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		serveAPIRequest(app, w, r)
		var response struct {
			Data struct {
				CLI struct {
					Commands  []string
					Discovery cliCommandCatalog
				}
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		catalog := response.Data.CLI.Discovery
		if catalog.Status == "scanning" {
			continue
		}
		if catalog.Status != "ready" || !slices.Equal(response.Data.CLI.Commands, cliCommands) || w.Header().Get("Cache-Control") != "private, no-cache" || w.Header().Get("ETag") == "" {
			t.Fatalf("unexpected capabilities %d %s", w.Code, w.Body)
		}
		return catalog, w.Header().Get("ETag")
	}
	t.Fatal("discovery did not finish")
	return cliCommandCatalog{}, ""
}

func TestCLIDiscoverySharesOneScanAndExposesOnlyHelp(t *testing.T) {
	g := newTestGateway(t, "shared")
	start, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	g.cli.run = func(ctx context.Context, _ string, args []string, _ json.RawMessage, dir string) ([]byte, error) {
		calls.Add(1)
		if dir == "" || dir == g.cli.root || strings.HasPrefix(dir, g.cli.root+string(os.PathSeparator)) {
			t.Error("discovery used the account store")
		}
		switch strings.Join(args, " ") {
		case "--version":
			close(start)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []byte("douyin-open-cli version 2.0.0"), nil
		case "help":
			return []byte("Usage:\n  douyin-open-cli [command]\n\nAvailable Commands:\n  comment  Comments"), nil
		case "help comment":
			return []byte("Usage:\n  douyin-open-cli comment [command]\n\nAvailable Commands:\n  reply  Reply"), nil
		case "help comment reply":
			return []byte("Official reply help\n\nUsage:\n  douyin-open-cli comment reply [flags]"), nil
		}
		t.Errorf("unexpected CLI invocation %q", args)
		return nil, errors.New("unexpected invocation")
	}
	if r := g.request(t.Context(), "GET", "/api/v1/capabilities", "", ""); r.Code != 401 || calls.Load() != 0 {
		t.Fatal("unauthorized request started discovery")
	}
	scan := g.startCLIDiscovery()
	select {
	case <-start:
	case <-time.After(3 * time.Second):
		t.Fatal("scan did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if catalog := g.installedCLICommands(ctx); catalog.Status != "scanning" {
		t.Fatal(catalog)
	}
	var wait sync.WaitGroup
	for range 20 {
		wait.Go(func() {
			if g.startCLIDiscovery() != scan {
				t.Error("duplicate discovery")
			}
		})
	}
	wait.Wait()
	close(release)
	catalog, tag := readyCLICatalog(t, g.App)
	if catalog.Version != "2.0.0" || !slices.Equal(catalog.Commands, []string{"comment reply"}) || !slices.Equal(catalog.NewCommands, catalog.Commands) {
		t.Fatal(catalog)
	}
	for _, topic := range []string{"comment", "comment reply"} {
		raw := g.want(t, "POST", "run", `{"command":"help","topic":"`+topic+`"}`, 200)
		if !strings.Contains(string(raw), "douyin-open-cli "+topic) {
			t.Fatal(string(raw))
		}
	}
	g.want(t, "POST", "run", `{"command":"help comment reply"}`, 200)
	g.want(t, "POST", "run", `{"command":"help comment unknown"}`, 400)
	g.want(t, "POST", "run", `{"command":"comment reply","account_id":"A"}`, 400)
	r := httptest.NewRequest("GET", "/api/v1/capabilities", nil)
	r.Header.Set("Authorization", "Bearer shared")
	r.Header.Set("If-None-Match", tag)
	w := httptest.NewRecorder()
	g.mux.ServeHTTP(w, r)
	if w.Code != http.StatusNotModified || calls.Load() != 4 {
		t.Fatalf("cached lookup: HTTP %d, %d probes", w.Code, calls.Load())
	}
	if _, err := os.Stat(filepath.Join(g.cli.root, "accounts.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("discovery touched the account index")
	}
}

func TestCLIDiscoveryDiscardsReplacedOrIncompleteTrees(t *testing.T) {
	g := newTestGateway(t, "")
	enter := make(chan struct{})
	var fixed atomic.Bool
	var calls atomic.Int32
	g.cli.run = func(ctx context.Context, path string, args []string, _ json.RawMessage, _ string) ([]byte, error) {
		calls.Add(1)
		contents, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		switch strings.Join(args, " ") {
		case "--version":
			return []byte("douyin-open-cli version 2.0.0"), nil
		case "help":
			if string(contents) == "old" {
				close(enter)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []byte("Usage:\n  douyin-open-cli [command]\n\nAvailable Commands:\n  first\n  second"), nil
		case "help first":
			return []byte("Usage:\n  douyin-open-cli first [flags]"), nil
		case "help second":
			if fixed.Load() {
				return []byte("Usage:\n  douyin-open-cli second [flags]"), nil
			}
			return []byte("Unknown help topic\nUsage:\n  douyin-open-cli"), nil
		}
		return nil, errors.New("unexpected invocation")
	}
	old := g.startCLIDiscovery()
	select {
	case <-enter:
	case <-time.After(3 * time.Second):
		t.Fatal("old scan did not start")
	}
	next := g.cli.binary + ".replacement"
	if err := os.WriteFile(next, []byte("new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, g.cli.binary); err != nil {
		t.Fatal(err)
	}
	result := g.installedCLICommands(t.Context())
	<-old.done
	if old.catalog != nil || result.Status != "unavailable" || len(result.NewCommands) != 0 || len(result.help) != 0 {
		t.Fatal("partial or superseded command tree was published", result)
	}
	before := calls.Load()
	for range 5 {
		_ = g.installedCLICommands(t.Context())
	}
	if calls.Load() != before {
		t.Fatal("failed discovery reran on each request")
	}
	fixed.Store(true)
	g.cli.mu.Lock()
	g.cli.discovery.retryAt = time.Now().Add(-time.Second)
	g.cli.mu.Unlock()
	catalog, _ := readyCLICatalog(t, g.App)
	if !slices.Equal(catalog.NewCommands, []string{"first", "second"}) {
		t.Fatal(catalog)
	}
	if err := os.Remove(g.cli.binary); err != nil {
		t.Fatal(err)
	}
	if result := g.installedCLICommands(t.Context()); result.Status != "unavailable" || len(result.Commands) != 0 {
		t.Fatal("removed CLI still advertised commands", result)
	}
}
