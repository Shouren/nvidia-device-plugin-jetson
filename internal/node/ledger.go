package node

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func clientIdentity(procRoot string, pid int, birth uint64, ledger os.FileInfo) ([2]uint64, bool) {
	proc := filepath.Join(procRoot, strconv.Itoa(pid))
	key, err := processKey(proc)
	if birth == 0 || err != nil || key[1] != birth {
		return [2]uint64{}, false
	}
	mount, err := os.Stat(filepath.Join(proc, containerLedger))
	if err != nil || !os.SameFile(ledger, mount) {
		return [2]uint64{}, false
	}
	actualBirth, err := processBirth(proc)
	return key, err == nil && birth == actualBirth
}

func recheckClientIdentity(procRoot string, hostPID int, expected [2]uint64, ledger os.FileInfo) bool {
	current, ok := clientIdentity(procRoot, hostPID, expected[1], ledger)
	return ok && current == expected
}

func (m *Manager) updateClients(lease Lease, clients []int, observed uint64, births map[int]uint64) error {
	file, err := os.OpenFile(lease.Ledger(), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	identities := make(map[[2]uint64]uint64)
	for _, pid := range clients {
		if key, ok := clientIdentity("/proc", pid, births[pid], info); ok {
			identities[key] = uint64(pid)
		}
	}

	data, err := lockLedger(file)
	if err != nil {
		return err
	}
	// File.Close releases the lock.
	modern := len(data) >= confirmationLedgerBytes
	if modern {
		bootID, namespace := confirmationClockDomain()
		if namespace == 0 || !bytes.Equal(data[confirmationBootOffset:confirmationNSOffset], bootID[:]) ||
			binary.LittleEndian.Uint64(data[confirmationNSOffset:confirmationTimesOffset]) != namespace {
			observed = 0
		}
	}
	publishedAt := confirmationTime()
	if !currentConfirmation(publishedAt, observed) {
		observed = 0
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return err
	}
	for pos := ledgerHeaderBytes; pos < legacyLedgerBytes; pos += ledgerRecordBytes {
		record := data[pos : pos+ledgerRecordBytes]
		index := (pos - ledgerHeaderBytes) / ledgerRecordBytes
		pid := binary.LittleEndian.Uint64(record[0:8])
		birth := binary.LittleEndian.Uint64(record[8:16])
		if pid == 0 {
			continue
		}
		heartbeat := binary.LittleEndian.Uint64(record[16:24])
		if heartbeat != 0 && now.Nano() > int64(heartbeat)+m.options.HeartbeatTimeout.Nanoseconds() {
			log.Printf("lease %s: checking expired heartbeat for PID %d", lease.Generation, pid)
		}
		key := [2]uint64{pid, birth}
		hostPID := identities[key]
		// The post-query evidence can change before the ledger lock is held.
		if hostPID != 0 && !recheckClientIdentity("/proc", int(hostPID), key, info) {
			hostPID = 0
		}
		previous := binary.LittleEndian.Uint64(record[56:64]) &^ detachedFlag
		var confirmedAt uint64
		if hostPID == 0 && previous != 0 && slices.Contains(clients, int(previous)) {
			// The client appears in MPS, but its process or mount evidence is incomplete.
			hostPID = binary.LittleEndian.Uint64(record[56:64])
			if !modern {
				hostPID |= detachedFlag
			}
		} else if hostPID == 0 {
			committed := binary.LittleEndian.Uint64(record[24:32])
			pending := binary.LittleEndian.Uint64(record[32:40])
			managed := binary.LittleEndian.Uint64(record[40:48])
			if previous != 0 && slotCanReap(data, index) && committed == 0 && pending == 0 && managed == 0 &&
				hostProcessGone(previous, birth) {
				clear(record)
				if len(data) == ledgerBytes {
					data[confirmationLedgerBytes+index] = 0
				}
			} else if previous != 0 {
				hostPID = previous | detachedFlag
			}
		} else if modern {
			confirmedAt = observed
		} else {
			// Old Hooks have no expiry check. Keep the PID for exit accounting.
			hostPID |= detachedFlag
		}

		if modern {
			offset := confirmationTimesOffset + index*8
			stamp := data[offset : offset+8]
			previousStamp := binary.LittleEndian.Uint64(stamp)
			if confirmedAt == 0 || !currentConfirmation(publishedAt, previousStamp) ||
				binary.LittleEndian.Uint64(record[56:64]) != hostPID {
				clear(record[48:56])
			}
			binary.LittleEndian.PutUint64(stamp, confirmedAt)
		} else {
			clear(record[48:56])
		}
		binary.LittleEndian.PutUint64(record[56:64], hostPID)
	}
	return writeClientState(file, data)
}

func currentConfirmation(now, observed uint64) bool {
	return observed != 0 && now >= observed && now-observed < uint64(confirmationLifetime)
}

func lockLedger(file *os.File) ([]byte, error) {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != ledgerBytes && info.Size() != confirmationLedgerBytes && info.Size() != legacyLedgerBytes {
		return nil, fmt.Errorf("unsupported ledger size %d", info.Size())
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return nil, err
	}
	version := binary.LittleEndian.Uint64(data[8:16])
	if (len(data) == ledgerBytes && version != ledgerVersion) ||
		(len(data) == confirmationLedgerBytes && version != confirmationLedgerVersion) ||
		(len(data) == legacyLedgerBytes && version != legacyLedgerVersion) {
		return nil, fmt.Errorf("unsupported ledger version %d", version)
	}
	return data, nil
}

func writeClientState(file *os.File, data []byte) error {
	var zero [ledgerRecords * 8]byte
	if len(data) >= confirmationLedgerBytes {
		// Invalidate before changing client identities. An interrupted update
		// cannot publish a fresh timestamp for the old PID or its calibration.
		if _, err := file.WriteAt(zero[:], confirmationTimesOffset); err != nil {
			return err
		}
	}
	if len(data) == ledgerBytes {
		if _, err := file.WriteAt(data[confirmationLedgerBytes:], confirmationLedgerBytes); err != nil {
			return err
		}
	}
	if _, err := file.WriteAt(data[ledgerHeaderBytes:legacyLedgerBytes], ledgerHeaderBytes); err != nil {
		return err
	}
	if len(data) >= confirmationLedgerBytes {
		_, err := file.WriteAt(data[confirmationTimesOffset:confirmationLedgerBytes], confirmationTimesOffset)
		return err
	}
	return nil
}

func (m *Manager) revokeLedger(lease Lease) error {
	file, err := os.OpenFile(lease.Ledger(), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := lockLedger(file)
	if err != nil {
		return err
	}
	if len(data) >= confirmationLedgerBytes {
		clear(data[confirmationTimesOffset:confirmationLedgerBytes])
	}
	for pos := ledgerHeaderBytes; pos < legacyLedgerBytes; pos += ledgerRecordBytes {
		record := data[pos : pos+ledgerRecordBytes]
		clear(record[48:56])
		if len(data) == legacyLedgerBytes {
			pid := binary.LittleEndian.Uint64(record[56:64])
			if pid != 0 {
				binary.LittleEndian.PutUint64(record[56:64], pid|detachedFlag)
			}
		}
	}
	return writeClientState(file, data)
}

func processKey(proc string) ([2]uint64, error) {
	var key [2]uint64
	status, err := os.Open(filepath.Join(proc, "status"))
	if err != nil {
		return key, err
	}
	defer status.Close()
	scanner := bufio.NewScanner(status)
	for scanner.Scan() {
		if raw, ok := strings.CutPrefix(scanner.Text(), "NSpid:"); ok {
			fields := strings.Fields(raw)
			if len(fields) > 0 {
				key[0], err = strconv.ParseUint(fields[len(fields)-1], 10, 64)
				if err != nil {
					return key, err
				}
			}
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return key, err
	}
	if key[0] == 0 {
		return key, fmt.Errorf("missing PID namespace identity for %s", proc)
	}
	key[1], err = processBirth(proc)
	return key, err
}

func processBirth(proc string) (uint64, error) {
	stat, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return 0, err
	}
	end := bytes.LastIndex(stat, []byte(") "))
	if end >= 0 {
		fields := bytes.Fields(stat[end+2:])
		if len(fields) >= 20 {
			return strconv.ParseUint(string(fields[19]), 10, 64)
		}
	}
	return 0, fmt.Errorf("incomplete process start time for %s", proc)
}

func hostProcessGone(pid, birth uint64) bool {
	return hostProcessGoneAt(filepath.Join(procRoot, strconv.FormatUint(pid, 10)), birth)
}

const (
	detachedFlag            uint64 = 1 << 63
	DefaultHeartbeatTimeout        = 3 * time.Minute
)
