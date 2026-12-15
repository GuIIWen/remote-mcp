//go:build windows

package main

import (
	"context"
	"os"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

func reloadSignals() []os.Signal {
	return nil
}

func watchReloadSignal(context.Context, func()) func() {
	return func() {}
}
