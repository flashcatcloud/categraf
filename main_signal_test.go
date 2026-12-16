package main

import (
	"os"
	"syscall"
	"testing"
)

func TestSignalsCoalesceAndPreferStop(t *testing.T) {
	stop := make(chan os.Signal, 1)
	hup := make(chan os.Signal, cap(reloads))
	hup <- syscall.SIGHUP
	calls := 0
	sig := serveSignals(stop, hup, func() error {
		calls++
		if calls > 2 {
			t.Fatal("queued reload delayed shutdown")
		}
		for range 12 {
			select {
			case hup <- syscall.SIGHUP:
			default:
			}
		}
		if len(hup) != 1 {
			t.Fatalf("pending reloads=%d", len(hup))
		}
		if calls == 2 {
			stop <- syscall.SIGTERM
		}
		return nil
	})
	if sig != syscall.SIGTERM || calls != 2 {
		t.Fatalf("signal=%v calls=%d", sig, calls)
	}
}
