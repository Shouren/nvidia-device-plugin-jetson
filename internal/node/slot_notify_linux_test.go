//go:build linux

package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSlotNotificationWakesOnlyItsLease(t *testing.T) {
	watcher, err := newSlotWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()
	lease := Lease{Directory: t.TempDir(), Generation: "first"}
	other := Lease{Directory: t.TempDir(), Generation: "second"}
	for _, l := range []Lease{lease, other} {
		if err := os.WriteFile(l.Ledger(), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := watcher.watch(l); err != nil {
			t.Fatal(err)
		}
	}

	alias := filepath.Join(t.TempDir(), "mounted-ledger")
	if err := os.Link(lease.Ledger(), alias); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(alias, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	times := []unix.Timespec{{Nsec: unix.UTIME_NOW}, {Nsec: unix.UTIME_NOW}}
	for i := 0; i < 2; i++ {
		if err := unix.UtimesNanoAt(fd, "", times, unix.AT_EMPTY_PATH); err != nil {
			t.Fatal(err)
		}
		select {
		case <-watcher.wake:
			if pending := watcher.take(); len(pending) != 1 || !pending[lease.Generation] {
				t.Fatalf("notified leases = %v", pending)
			}
		case <-time.After(time.Second):
			t.Fatal("ledger timestamp change did not wake the watcher")
		}
	}
}
