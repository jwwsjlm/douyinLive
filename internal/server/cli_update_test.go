package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func cliFixture(t *testing.T, version, name string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+version, "-o", path, "./testdata/cliupdate")
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build CLI fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func cliTestArchive(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if strings.HasSuffix(name, ".exe") {
		w := zip.NewWriter(&buf)
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&buf)
		w := tar.NewWriter(gz)
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func TestCLIUpdate(t *testing.T) {
	name, ext := "douyin-open-cli", ".tar.gz"
	if runtime.GOOS == "windows" {
		name, ext = name+".exe", ".zip"
	}
	old := cliFixture(t, "1.0.1", name)
	next := cliFixture(t, "1.0.2", name)
	asset := fmt.Sprintf("douyin-open-cli-1.0.2-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext)
	pkg := cliTestArchive(t, name, next)
	wrong := cliTestArchive(t, name, old)
	line := fmt.Sprintf("%x  %s\n", sha256.Sum256(pkg), asset)
	for _, tc := range []struct {
		name, manifest string
		body           []byte
		success        bool
	}{
		{"upgrade", line, pkg, true},
		{"wrong digest", fmt.Sprintf("%064d  %s\n", 0, asset), pkg, false},
		{"ambiguous digest", line + line, pkg, false},
		{"missing asset", fmt.Sprintf("%x  other.zip\n", sha256.Sum256(pkg)), pkg, false},
		{"wrong executable version", fmt.Sprintf("%x  %s\n", sha256.Sum256(wrong), asset), wrong, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testAPIApp(t, "key")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/SHA256SUMS-1.0.2":
					fmt.Fprint(w, tc.manifest)
				case "/" + asset:
					if len(app.cli.slots) != 0 {
						t.Error("CLI execution slots were held during download")
					}
					_, _ = w.Write(tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, old, 0755); err != nil {
				t.Fatal(err)
			}
			app.cli.binary = path
			var prior *cliDiscoveryScan
			var oldTag string
			if tc.success {
				catalog, tag := readyCLICatalog(t, app)
				if catalog.Version != "1.0.1" || !slices.Equal(catalog.NewCommands, []string{"legacy list"}) {
					t.Fatal("initial CLI catalog", catalog)
				}
				prior, oldTag = app.startCLIDiscovery(), tag
			}
			checked, err := app.updateCLI(t.Context(), path, server.Client(), server.URL, false)
			if err != nil || checked.Current != "1.0.1" || checked.Latest != "1.0.2" || !*checked.Available || checked.Updated {
				t.Fatalf("check only: %+v, %v", checked, err)
			}
			installed, err := app.updateCLI(t.Context(), path, server.Client(), server.URL, true)
			want := old
			if tc.success {
				want = next
				if err != nil || installed.Current != "1.0.2" || *installed.Available || !installed.Updated {
					t.Fatalf("upgrade: %+v, %v", installed, err)
				}
				app.cli.mu.Lock()
				refreshStarted := app.cli.discovery != nil && app.cli.discovery != prior
				app.cli.mu.Unlock()
				if !refreshStarted {
					t.Fatal("installation did not start command discovery")
				}
				catalog, tag := readyCLICatalog(t, app)
				if catalog.Version != "1.0.2" || !slices.Equal(catalog.NewCommands, []string{"comment list"}) || tag == oldTag {
					t.Fatal("installed CLI catalog", catalog)
				}
				if again, err := app.updateCLI(t.Context(), path, server.Client(), server.URL, true); err != nil || again.Updated || again.Current != "1.0.2" {
					t.Fatalf("already current: %+v, %v", again, err)
				}
			} else if err == nil || installed.Updated {
				t.Fatalf("unexpected upgrade: %+v, %v", installed, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("incorrect active binary after update: %v", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("unexpected update leftovers: %v, %v", entries, err)
			}
		})
	}
}

func TestCLIAutoUpdateConfig(t *testing.T) {
	path := writeConfigFixture(t)
	resetConfigGlobalsForTest(t, "--config", path)
	check := func(want bool) {
		t.Helper()
		cfg, err := NewConfig()
		if err != nil || cfg.API.CLIAutoUpdate != want {
			t.Fatalf("expected cli_auto_update=%v, config error=%v", want, err)
		}
	}
	t.Setenv("APP_CLI_AUTO_UPDATE", "")
	check(true)
	if err := os.WriteFile(path, []byte("api:\n  cli_auto_update: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	t.Setenv("APP_CLI_AUTO_UPDATE", "true")
	check(true)
}

func TestCLIGatewayConfig(t *testing.T) {
	path := writeConfigFixture(t)
	resetConfigGlobalsForTest(t, "--config", path)
	t.Setenv("APP_CLI_CONCURRENCY", "")
	t.Setenv("APP_CLI_ACCOUNTS_DIR", "")
	if err := os.WriteFile(path, []byte("api:\n  cli_concurrency: 3\n  cli_accounts_dir: test-accounts\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := NewConfig()
	if err != nil || cfg.API.CLIConcurrency != 3 || cfg.API.CLIAccountsDir != "test-accounts" {
		t.Fatalf("gateway YAML config: %v", err)
	}
	dir := t.TempDir()
	t.Setenv("APP_CLI_CONCURRENCY", "12")
	t.Setenv("APP_CLI_ACCOUNTS_DIR", dir)
	cfg, err = NewConfig()
	if err != nil || cfg.API.CLIConcurrency != 12 || cfg.API.CLIAccountsDir != dir {
		t.Fatalf("gateway env config: %v", err)
	}
	for _, invalid := range []string{"0", "65", "bad"} {
		t.Setenv("APP_CLI_CONCURRENCY", invalid)
		if _, err := NewConfig(); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}
