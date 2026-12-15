//go:build !windows

package main

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func reloadSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}

func watchReloadSignal(ctx context.Context, onReload func()) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, reloadSignals()...)
	done := make(chan struct{})
	stopCh := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-ch:
				onReload()
			}
		}
	}()
	return func() {
		once.Do(func() { close(stopCh) })
		<-done
	}
}
