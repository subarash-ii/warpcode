//go:build windows

package main

import (
	"errors"
	"os"
)

var errHopUnsupported = errors.New("hop via SIGHUP is not supported on Windows")

func hopSignalList() []os.Signal {
	return nil
}

func sendHopSignal(int) error {
	return errHopUnsupported
}
