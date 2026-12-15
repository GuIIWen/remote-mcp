//go:build !windows

package main

import (
	"os"
	"slices"
	"syscall"
	"testing"
)

func TestShutdownSignalsIncludeSIGTERM(t *testing.T) {
	sigs := shutdownSignals()
	if !slices.Contains(sigs, os.Interrupt) || !slices.Contains(sigs, os.Signal(syscall.SIGTERM)) {
		t.Fatalf("shutdownSignals() = %v, want os.Interrupt and SIGTERM", sigs)
	}
}
