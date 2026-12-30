//go:build !windows

package main

import (
	"os"
	"syscall"
)

func hopSignalList() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}
