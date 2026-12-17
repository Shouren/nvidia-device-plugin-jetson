package node

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSlotTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeSlotTestProcess(t *testing.T, root string, host, pid, birth int, group string) string {
	t.Helper()
	dir := filepath.Join(root, fmt.Sprint(host))
	writeSlotTestFile(t, filepath.Join(dir, "cgroup"), "0::"+group+"\n")
	writeSlotTestFile(t, filepath.Join(dir, "status"), fmt.Sprintf("NSpid:\t%d\t%d\n", host, pid))
	writeSlotTestFile(t, filepath.Join(dir, "stat"), fmt.Sprintf("%d (worker) %s%d", host, strings.Repeat("0 ", 19), birth))
	if err := os.MkdirAll(filepath.Join(dir, "ns"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "self/ns/time"), filepath.Join(dir, "ns/time")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestProcessSlotReclaimRechecksScopeAndSlotState(t *testing.T) {
	for _, test := range []struct {
		name          string
		change        func(t *testing.T, root, init string, lease Lease, data []byte)
		serverCurrent bool
		want          int
	}{
		{name: "dead and reused PID with a different birth", serverCurrent: true, want: 1},
		{name: "server no longer current"},
		{name: "container init replaced", serverCurrent: true, change: func(t *testing.T, root, init string, lease Lease, data []byte) {
			writeSlotTestFile(t, filepath.Join(init, "stat"), "100 (init) "+strings.Repeat("0 ", 19)+"11")
		}},
		{name: "mount replaced", serverCurrent: true, change: func(t *testing.T, root, init string, lease Lease, data []byte) {
			path := filepath.Join(init, containerLedger)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			writeSlotTestFile(t, path, "replacement")
		}},
		{name: "in-flight reservation appeared", serverCurrent: true, change: func(t *testing.T, root, init string, lease Lease, data []byte) {
			binary.LittleEndian.PutUint64(data[ledgerHeaderBytes+32:], 1)
		}},
		{name: "slot replaced", serverCurrent: true, change: func(t *testing.T, root, init string, lease Lease, data []byte) {
			binary.LittleEndian.PutUint64(data[ledgerHeaderBytes+16:], 2)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeSlotTestFile(t, filepath.Join(root, "self/ns/time"), "")
			const group = "/kubepods/pod1/cri-containerd-abc.scope"
			init := writeSlotTestProcess(t, root, 100, 1, 10, group)
			writeSlotTestFile(t, filepath.Join(init, "ns/pid"), "")
			writeSlotTestProcess(t, root, 301, 7, 200, group+"/descendant")
			writeSlotTestProcess(t, root, 302, 8, 300, group)
			// The same local PID and birth in a different container cannot
			// keep this lease's slot alive.
			writeSlotTestProcess(t, root, 401, 7, 100, group+"-unrelated")
			lease := Lease{Directory: root}
			data := make([]byte, ledgerBytes)
			binary.LittleEndian.PutUint64(data[8:16], ledgerVersion)
			for i, key := range [][2]uint64{{7, 100}, {8, 300}, {9, 400}} {
				start := ledgerHeaderBytes + i*ledgerRecordBytes
				binary.LittleEndian.PutUint64(data[start:], key[0])
				binary.LittleEndian.PutUint64(data[start+8:], key[1])
				binary.LittleEndian.PutUint64(data[start+16:], 1)
				binary.LittleEndian.PutUint64(data[start+48:], 99)
				binary.LittleEndian.PutUint64(data[confirmationTimesOffset+i*8:], 42)
				if i < 2 {
					data[confirmationLedgerBytes+i] = slotReapSafe
				}
			}
			if err := os.WriteFile(lease.Ledger(), data, 0600); err != nil {
				t.Fatal(err)
			}
			mount := filepath.Join(init, containerLedger)
			if err := os.MkdirAll(filepath.Dir(mount), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(lease.Ledger(), mount); err != nil {
				t.Fatal(err)
			}
			candidates, info, err := snapshotUnmapped(lease)
			if err != nil || len(candidates) != 2 {
				t.Fatalf("snapshot = %v, %v", candidates, err)
			}
			scope, err := inspectScope(init, "abc", info)
			if err != nil {
				t.Fatal(err)
			}
			live, err := liveScopedProcesses(root, scope)
			if err != nil {
				t.Fatal(err)
			}
			if test.change != nil {
				test.change(t, root, init, lease, data)
				if err := os.WriteFile(lease.Ledger(), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := reclaimSlots(lease, info, scope, candidates, live, func() bool { return test.serverCurrent })
			if err != nil || got != test.want {
				t.Fatalf("reap = %d, %v, want %d", got, err, test.want)
			}
			result, err := os.ReadFile(lease.Ledger())
			if err != nil {
				t.Fatal(err)
			}
			if test.want == 1 && (binary.LittleEndian.Uint64(result[ledgerHeaderBytes:]) != 0 ||
				binary.LittleEndian.Uint64(result[ledgerHeaderBytes+48:]) != 0 ||
				binary.LittleEndian.Uint64(result[confirmationTimesOffset:]) != 0 ||
				result[confirmationLedgerBytes] != 0) {
				t.Fatal("reclaimed slot or confirmation metadata remain populated")
			}
			for i, pid := range []uint64{8, 9} {
				if got := binary.LittleEndian.Uint64(result[ledgerHeaderBytes+(i+1)*ledgerRecordBytes:]); got != pid {
					t.Fatalf("live or retained slot = %d, want %d", got, pid)
				}
			}
		})
	}
}

func TestIncompleteScopedProcessAbortsCensus(t *testing.T) {
	for _, missing := range []string{"cgroup", "status", "stat", "ns/time"} {
		t.Run(missing, func(t *testing.T) {
			root := t.TempDir()
			writeSlotTestFile(t, filepath.Join(root, "self/ns/time"), "")
			const group = "/kubepods/worker"
			proc := writeSlotTestProcess(t, root, 301, 7, 200, group)
			if err := os.Remove(filepath.Join(proc, missing)); err != nil {
				t.Fatal(err)
			}
			if live, err := liveScopedProcesses(root, processScope{group: processCgroup{path: group}}); err == nil || live != nil {
				t.Fatalf("incomplete live process returned census %v, %v", live, err)
			}
			if hostProcessGoneAt(proc, 200) {
				t.Fatal("incomplete process falsely identified as gone")
			}
		})
	}
}

func TestIncompleteProcessCanSkipConfirmedExitOrReuse(t *testing.T) {
	root := t.TempDir()
	writeSlotTestFile(t, filepath.Join(root, "self/ns/time"), "")
	proc := writeSlotTestProcess(t, root, 301, 7, 200, "/kubepods/worker")
	if err := incompleteProcess(proc, 100, os.ErrNotExist); err != nil {
		t.Fatalf("replaced identity: %v", err)
	}
	if err := incompleteProcess(proc, 200, os.ErrNotExist); err == nil {
		t.Fatal("accepted original identity with missing evidence")
	}
	if err := os.RemoveAll(proc); err != nil {
		t.Fatal(err)
	}
	if err := incompleteProcess(proc, 200, os.ErrNotExist); err != nil {
		t.Fatalf("removed process directory: %v", err)
	}
}
