//go:build linux

package node

import (
	"encoding/hex"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func confirmationTime() uint64 {
	var now unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &now) != nil || now.Nano() <= 0 {
		return 0
	}
	return uint64(now.Nano())
}

func confirmationClockDomain() (bootID [16]byte, namespace uint64) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return bootID, 0
	}
	id, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(string(raw)), "-", ""))
	if err != nil || len(id) != len(bootID) {
		return bootID, 0
	}
	var stat unix.Stat_t
	if unix.Stat("/proc/self/ns/time", &stat) != nil || stat.Ino == 0 {
		return bootID, 0
	}
	copy(bootID[:], id)
	return bootID, stat.Ino
}
