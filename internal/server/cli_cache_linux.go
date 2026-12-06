package server

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var errCLINativeCache = &cliFailure{503, "cli_sdk_cache_unavailable", "CLI 设备 SDK 缓存不可用", "请为程序目录或服务用户的 XDG_CACHE_HOME 提供可加载动态库的位置"}

// SDK device identities stay in the account volume. Only the SDK's native libraries need an executable filesystem.
func cliDeviceCache(binary, dir string) (string, error) {
	cache := filepath.Join(dir, "cache")
	var fs unix.Statfs_t
	if os.MkdirAll(cache, 0700) != nil || unix.Statfs(cache, &fs) != nil {
		return "", errCLIAccountStore
	}
	if fs.Flags&unix.ST_NOEXEC == 0 {
		return cache, nil
	}
	native := filepath.Join(filepath.Dir(binary), ".douyin-cli-native")
	if !usableSDKLibraryDir(native) {
		userCache, err := os.UserCacheDir()
		if err != nil {
			return "", errCLINativeCache
		}
		native = filepath.Join(userCache, "DouyinLive", "cli-native")
		if !usableSDKLibraryDir(native) {
			return "", errCLINativeCache
		}
	}
	// Preserve the existing per-account device.cache when a deployment changes its mount options.
	apps := filepath.Join(cache, "pc-device-sdk-go", "apps")
	runtimeCache := filepath.Join(dir, "sdk-cache")
	sdk := filepath.Join(runtimeCache, "pc-device-sdk-go")
	for _, path := range []string{apps, sdk} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return "", errCLIAccountStore
		}
	}
	for name, target := range map[string]string{"native": native, "apps": "../../cache/pc-device-sdk-go/apps"} {
		path := filepath.Join(sdk, name)
		old, err := os.Readlink(path)
		switch {
		case err == nil && old == target:
			continue
		case err == nil:
			// The installation may have moved since this slot was last used.
			if err := os.Remove(path); err != nil {
				return "", errCLIAccountStore
			}
		case !errors.Is(err, os.ErrNotExist):
			return "", errCLIAccountStore
		}
		if err := os.Symlink(target, path); err != nil {
			return "", errCLIAccountStore
		}
	}
	return runtimeCache, nil
}

func usableSDKLibraryDir(path string) bool {
	var fs unix.Statfs_t
	return os.MkdirAll(path, 0700) == nil && unix.Access(path, unix.X_OK) == nil &&
		unix.Statfs(path, &fs) == nil && fs.Flags&unix.ST_NOEXEC == 0
}
