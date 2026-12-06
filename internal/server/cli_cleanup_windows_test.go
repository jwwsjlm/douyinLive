package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func holdFileAgainstDeletion(t *testing.T, path string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		if err := windows.CloseHandle(h); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(release)
	return release
}

func TestCLILogoutRetriesLocalCleanup(t *testing.T) {
	g := newTestGateway(t, "")
	a := g.enroll(t, "A")
	dir := g.cli.slotDir(a.Slot)
	file := filepath.Join(dir, "cache", "in-use")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	release := holdFileAgainstDeletion(t, file)
	if code := g.want(t, "DELETE", "accounts/A", "", 503); string(code) != "cli_cleanup_pending" {
		t.Fatal(string(code))
	}
	g = g.restart(t)
	if list := g.want(t, "GET", "accounts", "", 200); !bytes.Contains(list, []byte(`"status":"logout_pending"`)) {
		t.Fatal(string(list))
	}
	g.want(t, "GET", "accounts/A/status", "", 409)
	release()
	g.want(t, "DELETE", "accounts/A", "", 200)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old slot survived: %v", err)
	}
	g.want(t, "GET", "accounts/A/status", "", 404)
}

func TestCLIRebindRetriesOldCredentialCleanup(t *testing.T) {
	for _, recovery := range []string{"complete", "status after restart"} {
		t.Run(recovery, func(t *testing.T) {
			g := newTestGateway(t, "")
			a := g.enroll(t, "A")
			dir := g.cli.slotDir(a.Slot)
			release := holdFileAgainstDeletion(t, filepath.Join(dir, "auth", "test-identity"))
			v := g.begin(t, "A")
			g.scan(t, v, "A")
			path := "logins/" + v.LoginID + "/complete"
			if code := g.want(t, "POST", path, "", 503); string(code) != "cli_cleanup_pending" {
				t.Fatal(string(code))
			}
			if recovery == "status after restart" {
				g = g.restart(t)
			}
			if list := g.want(t, "GET", "accounts", "", 200); !bytes.Contains(list, []byte(`"status":"cleanup_pending"`)) {
				t.Fatal(string(list))
			}
			release()
			if recovery == "complete" {
				g.want(t, "POST", path, "", 200)
			}
			g.want(t, "GET", "accounts/A/status", "", 200)
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old credentials survived: %v", err)
			}
			g = g.restart(t)
			g.want(t, "GET", "accounts/A/status", "", 200)
		})
	}
}
