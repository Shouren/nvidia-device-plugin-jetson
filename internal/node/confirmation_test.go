package node

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMPSQueryFailureRevokesConfirmation(t *testing.T) {
	ctx := context.Background()
	fake := &independentMPS{clientErr: errors.New("MPS query timed out")}
	manager, _ := newIndependentManager(t, fake)
	leases, err := manager.Allocate(ctx, Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}})
	if err != nil {
		t.Fatal(err)
	}
	lease := leases[0]
	data, err := os.ReadFile(lease.Ledger())
	if err != nil {
		t.Fatal(err)
	}
	record := data[ledgerHeaderBytes : ledgerHeaderBytes+ledgerRecordBytes]
	for index, value := range []uint64{42, 17, 1, 100, 20, 5, 12, 4242} {
		binary.LittleEndian.PutUint64(record[index*8:], value)
	}
	binary.LittleEndian.PutUint64(data[confirmationTimesOffset:], 1)
	if err := os.WriteFile(lease.Ledger(), data, 0600); err != nil {
		t.Fatal(err)
	}

	manager.reconcile(ctx, independentEvidence{binding: &Binding{PodUID: "original"}})

	data, err = os.ReadFile(lease.Ledger())
	if err != nil {
		t.Fatal(err)
	}
	if stamp := binary.LittleEndian.Uint64(data[confirmationTimesOffset:]); stamp != 0 {
		t.Errorf("failed query left a confirmation timestamp: %d", stamp)
	}
	record = data[ledgerHeaderBytes : ledgerHeaderBytes+ledgerRecordBytes]
	for index, want := range []uint64{42, 17, 1, 100, 20, 5, 0, 4242} {
		if got := binary.LittleEndian.Uint64(record[index*8:]); got != want {
			t.Errorf("process record field %d: got %d, want %d", index, got, want)
		}
	}
	if len(manager.leases) != 1 || len(fake.stops) != 0 {
		t.Fatal("query failure changed the lifetime of the lease")
	}
}

func TestClientIdentityRejectsPIDReuseDuringMPSQuery(t *testing.T) {
	procRoot := t.TempDir()
	proc := filepath.Join(procRoot, "321")
	mount := filepath.Join(proc, "root", "run", "jetson-gpumem")
	if err := os.MkdirAll(mount, 0700); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(mount, "ledger")
	if err := os.WriteFile(ledger, nil, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "status"), []byte("NSpid:\t321\t7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stat := filepath.Join(proc, "stat")
	writeBirth := func(birth string) {
		t.Helper()
		if err := os.WriteFile(stat, []byte("321 (worker) "+strings.Repeat("0 ", 19)+birth), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeBirth("100")
	births := snapshotClientBirths(procRoot)
	if key, ok := clientIdentity(procRoot, 321, births[321], info); !ok || key != [2]uint64{7, 100} {
		t.Fatalf("stable client not recognized: %v, %t", key, ok)
	}
	writeBirth("200")
	if _, ok := clientIdentity(procRoot, 321, births[321], info); ok {
		t.Fatal("reused PID confirmed by a response for the old client")
	}
	if _, ok := clientIdentity(procRoot, 321, 0, info); ok {
		t.Fatal("client confirmed without a pre-query identity")
	}
	if key, ok := clientIdentity(procRoot, 321, snapshotClientBirths(procRoot)[321], info); !ok || key != [2]uint64{7, 200} {
		t.Fatalf("new query did not confirm the new identity: %v, %t", key, ok)
	}
}

func TestClientIdentityRecheckBeforePublication(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    string
		birth     string
		remounted bool
		want      bool
	}{
		{name: "unchanged", status: "NSpid:\t321\t7\n", birth: "100", want: true},
		{name: "changed container PID", status: "NSpid:\t321\t8\n", birth: "100"},
		{name: "missing container PID", status: "", birth: "100"},
		{name: "changed startup time", status: "NSpid:\t321\t7\n", birth: "200"},
		{name: "changed ledger mount", status: "NSpid:\t321\t7\n", birth: "100", remounted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			proc := filepath.Join(root, "321")
			mount := filepath.Join(proc, "root", "run", "jetson-gpumem")
			ledger := filepath.Join(mount, "ledger")
			if err := os.MkdirAll(mount, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(ledger, "expected ledger")
			info, err := os.Stat(ledger)
			if err != nil {
				t.Fatal(err)
			}
			status := filepath.Join(proc, "status")
			stat := filepath.Join(proc, "stat")
			statPrefix := "321 (worker) " + strings.Repeat("0 ", 19)
			write(status, "NSpid:\t321\t7\n")
			write(stat, statPrefix+"100")
			key, ok := clientIdentity(root, 321, 100, info)
			if !ok {
				t.Fatal("test setup: client was not observed after the query")
			}

			write(status, test.status)
			write(stat, statPrefix+test.birth)
			if test.remounted {
				// Keep the original inode alive so the replacement differs.
				if err := os.Rename(ledger, ledger+".old"); err != nil {
					t.Fatal(err)
				}
				write(ledger, "replacement ledger")
			}

			if got := recheckClientIdentity(root, 321, key, info); got != test.want {
				t.Fatalf("publish confirmation = %t, want %t", got, test.want)
			}
		})
	}
}
