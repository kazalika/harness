//go:build !windows

package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

func isAddrInUse(err error) bool {
	return errors.Is(err, unix.EADDRINUSE)
}

func hotRestartExec(path string, args []string, env []string) error {
	return unix.Exec(path, args, env)
}
