//go:build !windows

package server

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockCLIStore(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
