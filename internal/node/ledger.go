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
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func (m *Manager) updateClients(lease Lease, clients []int) error {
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
		proc := filepath.Join("/proc", strconv.Itoa(pid))
		mount, err := os.Stat(filepath.Join(proc, "root/run/jetson-gpumem/ledger"))
		if err != nil || !os.SameFile(info, mount) {
			continue
		}
		key, err := processKey(proc)
		if err == nil {
			identities[key] = uint64(pid)
		}
	}

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	data := make([]byte, ledgerBytes)
	if _, err := io.ReadFull(file, data); err != nil {
		return err
	}
	if binary.LittleEndian.Uint64(data[8:16]) != ledgerVersion {
		return fmt.Errorf("unsupported ledger version")
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return err
	}
	for pos := ledgerHeaderBytes; pos < len(data); pos += ledgerRecordBytes {
		record := data[pos : pos+ledgerRecordBytes]
		pid := binary.LittleEndian.Uint64(record[0:8])
		birth := binary.LittleEndian.Uint64(record[8:16])
		if pid == 0 {
			continue
		}
		heartbeat := binary.LittleEndian.Uint64(record[16:24])
		if heartbeat != 0 && now.Nano() > int64(heartbeat)+m.options.HeartbeatTimeout.Nanoseconds() {
			log.Printf("lease %s: checking expired heartbeat for PID %d", lease.Generation, pid)
		}
		hostPID := identities[[2]uint64{pid, birth}]
		if hostPID == 0 {
			previous := binary.LittleEndian.Uint64(record[56:64]) &^ detachedFlag
			committed := binary.LittleEndian.Uint64(record[24:32])
			pending := binary.LittleEndian.Uint64(record[32:40])
			managed := binary.LittleEndian.Uint64(record[40:48])
			if previous != 0 && committed == 0 && pending == 0 && managed == 0 &&
				hostProcessGone(previous, birth) {
				clear(record)
				if _, err := file.WriteAt(record, int64(pos)); err != nil {
					return err
				}
				continue
			}
			if previous != 0 {
				hostPID = previous | detachedFlag
			}
		}
		binary.LittleEndian.PutUint64(record[56:64], hostPID)
		if _, err := file.WriteAt(record[56:64], int64(pos+56)); err != nil {
			return err
		}
	}
	return nil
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
	actual, err := processBirth(filepath.Join("/proc", strconv.FormatUint(pid, 10)))
	return os.IsNotExist(err) || (err == nil && actual != birth)
}

const (
	detachedFlag            uint64 = 1 << 63
	DefaultHeartbeatTimeout        = 3 * time.Minute
)
