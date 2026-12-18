package node

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallHookKeepsActiveLeasesAndReplacesOnDrain(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0755); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(state, leaseJournal)
	dest := filepath.Join(dir, "libcuda-quota.so")
	source := filepath.Join(dir, "bundled.so")
	elfHeader := make([]byte, 65)
	copy(elfHeader, elf.ELFMAG)
	elfHeader[4], elfHeader[5], elfHeader[6] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(elfHeader[16:], uint16(elf.ET_DYN))
	binary.LittleEndian.PutUint16(elfHeader[18:], uint16(elf.EM_AARCH64))
	binary.LittleEndian.PutUint32(elfHeader[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(elfHeader[52:], 64)
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	write(source, elfHeader)
	if err := InstallHook(source, dest, state); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(dest)
	if err != nil || first.Mode().Perm() != 0644 {
		t.Fatalf("installed hook stat=%v err=%v", first, err)
	}

	write(journal, []byte(`{"live":{}}`))
	if err := InstallHook(source, dest, state); err != nil {
		t.Fatalf("matching Hook must be reusable with live leases: %v", err)
	}
	again, err := os.Stat(dest)
	if err != nil || !os.SameFile(first, again) {
		t.Fatalf("matching Hook unexpectedly replaced: %v", err)
	}

	elfHeader[64] = 1
	write(source, elfHeader)
	if err := InstallHook(source, dest, state); err == nil {
		t.Fatal("replaced Hook while a lease was active")
	}
	old, err := os.ReadFile(dest)
	if err != nil || old[64] != 0 {
		t.Fatalf("previous Hook did not survive: %v", err)
	}

	write(journal, []byte(`{}`))
	lock, err := LockState(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := InstallHook(source, dest, state); err == nil {
		lock.Close()
		t.Fatal("installer did not honor the Manager state lock")
	}
	lock.Close()
	if err := InstallHook(source, dest, state); err != nil {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(dest); err != nil || !bytes.Equal(current, elfHeader) {
		t.Fatalf("new Hook missing after drain: %v", err)
	}
}
