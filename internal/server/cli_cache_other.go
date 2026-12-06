//go:build !linux

package server

import "path/filepath"

func cliDeviceCache(_ string, dir string) (string, error) {
	return filepath.Join(dir, "cache"), nil
}
