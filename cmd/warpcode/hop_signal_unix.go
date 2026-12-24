//go:build !windows

package main

import (
	"os"
	"syscall"
)

func hopSignalList() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}

func sendHopSignal(pid int) error {
	return syscall.Kill(pid, syscall.SIGHUP)
}
