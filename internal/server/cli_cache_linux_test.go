package server

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCLINoexecVolumeKeepsDeviceCachesPrivate(t *testing.T) {
	var fs unix.Statfs_t
	if err := unix.Statfs("/dev/shm", &fs); err != nil || fs.Flags&unix.ST_NOEXEC == 0 {
		t.Skip("requires a noexec tmpfs")
	}
	root, err := os.MkdirTemp("/dev/shm", "douyin-cache-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	binary := filepath.Join(t.TempDir(), "douyin-open-cli")
	for _, id := range []string{"A", "B"} {
		slot := filepath.Join(root, id)
		apps := filepath.Join(slot, "cache", "pc-device-sdk-go", "apps")
		if err := os.MkdirAll(apps, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(apps, "device.cache"), []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			cache, err := cliDeviceCache(binary, slot)
			if err != nil {
				t.Fatal(err)
			}
			sdk := filepath.Join(cache, "pc-device-sdk-go")
			native, err := filepath.EvalSymlinks(filepath.Join(sdk, "native"))
			if err != nil || native != filepath.Join(filepath.Dir(binary), ".douyin-cli-native") {
				t.Fatalf("native library path %q, %v", native, err)
			}
			got, err := os.ReadFile(filepath.Join(sdk, "apps", "device.cache"))
			if err != nil || string(got) != id {
				t.Fatalf("lost or shared device identity for %s: %v", id, err)
			}
		}
	}
}

func TestCLIRestoredSlotRecreatesMissingCache(t *testing.T) {
	slot := t.TempDir()
	if _, err := cliDeviceCache(filepath.Join(t.TempDir(), "douyin-open-cli"), slot); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(slot, "cache")); err != nil || !info.IsDir() {
		t.Fatalf("could not recreate the account cache: %v", err)
	}
}
