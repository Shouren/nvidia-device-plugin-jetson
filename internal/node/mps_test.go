package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const controlFixture = `#!/bin/sh
set -eu
proc="$MPS_TEST_PROC"
case "${1:-}" in
-d)
    mkdir "$proc/101"
    executable="$0"
    if [ -f "$proc/unknown-control" ]; then executable="$proc/unknown-control"; fi
    ln -s "$executable" "$proc/101/exe"
    printf '101 (daemon) %s100\n' "$MPS_TEST_STAT_FIELDS" >"$proc/101/stat"
    if [ -f "$proc/delay-pid" ]; then
        cp "$MPS_TEST_JOURNAL" "$proc/journal-at-launch"
        touch "$proc/launch-attempted"
        if [ -f "$proc/delay-launcher" ]; then exec sleep 30; fi
        exit 0
    fi
    printf '101\n' >"$CUDA_MPS_PIPE_DIRECTORY/nvidia-cuda-mps-control.pid"
    exit 0
    ;;
esac
IFS= read -r command
case "$command" in
    set_default_device_pinned_mem_limit*)
        if [ -f "$proc/fail-limit" ]; then echo 'error setting the limit'; fi
        printf '%s\n' "${command##* }" >"$proc/limit"
        ;;
    'start_server -uid '*)
        mkdir "$proc/202"
        if [ ! -f "$proc/no-server-birth" ]; then
            printf '202 (server) %s200\n' "$MPS_TEST_STAT_FIELDS" >"$proc/202/stat"
        fi
        ;;
    get_server_list) printf '202\n' ;;
    get_device_pinned_mem_limit*)
        touch "$proc/limit-queried"
        if [ -f "$proc/replace-server" ]; then
            printf '202 (server) %s300\n' "$MPS_TEST_STAT_FIELDS" >"$proc/202/stat"
        fi
        if [ -f "$proc/limit" ]; then cat "$proc/limit"; else printf '1M\n'; fi
        ;;
    quit)
        test -d "$CUDA_MPS_PIPE_DIRECTORY"
        test -d "$proc/101"
        printf 'quit\n' >>"$proc/quit"
        rm -rf "$proc/101" "$proc/202"
        if [ -f "$proc/quit-error" ]; then
            cp "$MPS_TEST_JOURNAL" "$proc/journal-at-quit"
            rm "$CUDA_MPS_PIPE_DIRECTORY/nvidia-cuda-mps-control.pid"
            touch "$CUDA_MPS_PIPE_DIRECTORY/control"
            exit 1
        fi
        ;;
    *) exit 1 ;;
esac
`

func newTestControl(t *testing.T, name string) Control {
	t.Helper()
	proc := t.TempDir()
	path := filepath.Join(t.TempDir(), name)
	writeMPSFixture(t, path, controlFixture, 0700)
	t.Setenv("MPS_TEST_PROC", proc)
	t.Setenv("MPS_TEST_STAT_FIELDS", strings.Repeat("0 ", 19))
	return Control{Binary: path, UID: os.Getuid(), GID: os.Getgid(), procDir: proc}
}

func writeMPSFixture(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func TestMPSCheckRequiresUnchangedServerBirth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		birth   uint64
		replace bool
		queried bool
		wantOK  bool
	}{
		{name: "stable", birth: 200, queried: true, wantOK: true},
		{name: "legacy missing identity"},
		{name: "PID reused before query", birth: 199},
		{name: "PID reused during query", birth: 200, replace: true, queried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control := newTestControl(t, "control")
			server := control.processDir(202)
			if err := os.Mkdir(server, 0700); err != nil {
				t.Fatal(err)
			}
			writeMPSFixture(t, filepath.Join(server, "stat"), "202 (server) "+strings.Repeat("0 ", 19)+"200", 0600)
			if tc.replace {
				writeMPSFixture(t, filepath.Join(control.procDir, "replace-server"), "", 0600)
			}
			lease := Lease{Pipe: t.TempDir(), ServerPID: 202, ServerBirth: tc.birth, LimitMiB: 1}
			if err := control.Check(context.Background(), lease); (err == nil) != tc.wantOK {
				t.Fatalf("Check = %v, want success %t", err, tc.wantOK)
			}
			_, err := os.Stat(filepath.Join(control.procDir, "limit-queried"))
			if (err == nil) != tc.queried {
				t.Fatalf("limit queried = %t, want %t", err == nil, tc.queried)
			}
		})
	}
}

func TestMPSRollbackStopsPartiallyStartedDaemon(t *testing.T) {
	for _, tc := range []struct{ binary, failure string }{
		{"control", "fail-limit"},
		{"nvidia-cuda-mps-control", "fail-limit"},
		{"control", "no-server-birth"},
	} {
		t.Run(tc.binary+"/"+tc.failure, func(t *testing.T) {
			control := newTestControl(t, tc.binary)
			writeMPSFixture(t, filepath.Join(control.procDir, tc.failure), "", 0600)
			manager, _ := newIndependentManager(t, &independentMPS{})
			manager.mps = control
			_, err := manager.Allocate(context.Background(), Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}})
			if err == nil || len(manager.leases) != 0 {
				t.Fatalf("partial allocation did not roll back: %v, %+v", err, manager.leases)
			}
			if _, err := os.Stat(filepath.Join(control.procDir, "quit")); err != nil {
				t.Fatalf("rollback skipped quit: %v", err)
			}
			entries, err := os.ReadDir(manager.options.PipeRoot)
			if err != nil || len(entries) != 0 {
				t.Fatalf("rollback left pipe directories: %v, %v", entries, err)
			}
		})
	}
}

func TestMPSDaemonIdentityWithStalePIDFile(t *testing.T) {
	control := newTestControl(t, "control")
	lease := Lease{Pipe: t.TempDir(), DaemonPID: 101, DaemonBirth: 100}
	writeMPSFixture(t, filepath.Join(lease.Pipe, "nvidia-cuda-mps-control.pid"), "101\n", 0600)
	if stopped, err := control.Stopped(lease); err != nil || !stopped {
		t.Fatalf("stale PID file for exited daemon: stopped=%t err=%v", stopped, err)
	}
	process := control.processDir(101)
	if err := os.Mkdir(process, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(control.Binary, filepath.Join(process, "exe")); err != nil {
		t.Fatal(err)
	}
	for _, birth := range []int{100, 200} {
		stat := fmt.Sprintf("101 (control) %s%d", strings.Repeat("0 ", 19), birth)
		writeMPSFixture(t, filepath.Join(process, "stat"), stat, 0600)
		if stopped, err := control.Stopped(lease); err != nil || stopped != (birth != 100) {
			t.Fatalf("stored daemon birth 100, current %d: stopped=%t err=%v", birth, stopped, err)
		}
	}
	// Without a recorded start time, verify the configured executable from
	// the PID file and keep the lease if executable ownership is ambiguous.
	lease.DaemonPID, lease.DaemonBirth = 0, 0
	if stopped, err := control.Stopped(lease); err != nil || stopped {
		t.Fatalf("configured control still running: stopped=%t err=%v", stopped, err)
	}
	other := filepath.Join(t.TempDir(), "control")
	writeMPSFixture(t, other, "", 0700)
	control.Binary = other
	if stopped, err := control.Stopped(lease); err == nil || stopped {
		t.Fatalf("different executable with the same name: stopped=%t err=%v", stopped, err)
	}
}

func TestMPSRollbackRetainsLeaseWhenDaemonIdentityIsUncertain(t *testing.T) {
	control := newTestControl(t, "control")
	writeMPSFixture(t, filepath.Join(control.procDir, "unknown-control"), "", 0700)
	manager, options := newIndependentManager(t, &independentMPS{})
	manager.mps = control
	_, err := manager.Allocate(context.Background(), Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}})
	if err == nil {
		t.Fatal("allocated an MPS lease whose daemon identity was unverified")
	}
	reopened, err := Open(options, control)
	if err != nil || len(reopened.leases) != 1 {
		t.Fatalf("uncertain rollback did not persist exactly one lease: %v", err)
	}
	for _, lease := range reopened.leases {
		if lease.Status != "retiring" {
			t.Fatalf("lease has status %q, want retiring", lease.Status)
		}
		checkIndependentFiles(t, lease, true)
	}
	if _, err := os.Stat(filepath.Join(control.procDir, "quit")); !os.IsNotExist(err) {
		t.Fatalf("rollback issued quit to an unverified process: %v", err)
	}
}

func TestMPSLateDaemonRetainsLeaseAcrossManagerRestart(t *testing.T) {
	for _, label := range []string{"launcher still running", "launcher returned"} {
		t.Run(label, func(t *testing.T) {
			control := newTestControl(t, "control")
			writeMPSFixture(t, filepath.Join(control.procDir, "delay-pid"), "", 0600)
			if label == "launcher still running" {
				writeMPSFixture(t, filepath.Join(control.procDir, "delay-launcher"), "", 0600)
			}
			manager, options := newIndependentManager(t, &independentMPS{})
			manager.mps = control
			t.Setenv("MPS_TEST_JOURNAL", manager.journal())
			var ctx context.Context
			var cancel context.CancelFunc
			wantErr := context.Canceled
			if label == "launcher still running" {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 1500*time.Millisecond)
				wantErr = context.DeadlineExceeded
			}
			defer cancel()
			batch := Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}, {"mem-02"}}}
			allocationDone := make(chan error, 1)
			go func() {
				_, err := manager.Allocate(ctx, batch)
				allocationDone <- err
			}()
			deadline := time.After(3 * time.Second)
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			launched := filepath.Join(control.procDir, "launch-attempted")
			for {
				if _, err := os.Stat(launched); err == nil {
					break
				}
				select {
				case <-tick.C:
				case <-deadline:
					t.Fatal("daemon launcher never ran")
				}
			}

			journal := readMPSJournal(t, filepath.Join(control.procDir, "journal-at-launch"))
			if len(journal) != 2 {
				t.Fatalf("batch journal had %d members", len(journal))
			}
			for _, lease := range journal {
				want := daemonNotStarted
				if lease.IDs[0] == "mem-01" {
					want = daemonStarting
				}
				if lease.DaemonLaunch != want || lease.DaemonPID != 0 {
					t.Fatalf("unexpected start intent for %s: %+v", lease.IDs[0], lease)
				}
			}
			if wantErr == context.Canceled {
				cancel()
			}
			if err := <-allocationDone; err == nil || ctx.Err() != wantErr ||
				(wantErr == context.DeadlineExceeded && !errors.Is(err, wantErr)) {
				t.Fatalf("allocation returned %v with context %v, want %v", err, ctx.Err(), wantErr)
			}
			reopened, err := Open(options, control)
			if err != nil || len(reopened.leases) != 1 {
				t.Fatalf("rollback must retain the attempted lease only: %v", err)
			}
			var pending Lease
			for _, pending = range reopened.leases {
				if pending.IDs[0] != "mem-01" || pending.Status != "retiring" || pending.DaemonLaunch != daemonStarting {
					t.Fatalf("wrong pending lease: %+v", pending)
				}
			}
			checkIndependentFiles(t, pending, true)
			reopened.reconcile(context.Background(), independentEvidence{})
			if _, err := reopened.Allocate(context.Background(), Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}}); err == nil {
				t.Fatal("device ID was reusable before the delayed daemon was identified")
			}
			writeMPSFixture(t, filepath.Join(pending.Pipe, "nvidia-cuda-mps-control.pid"), "101\n", 0600)
			reopened.reconcile(context.Background(), independentEvidence{})
			if len(reopened.leases) != 0 {
				t.Fatal("confirmed delayed daemon was not reclaimed")
			}
			if _, err := os.Stat(filepath.Join(control.procDir, "quit")); err != nil {
				t.Fatalf("delayed daemon did not receive quit: %v", err)
			}
			checkIndependentFiles(t, pending, false)

			for _, flag := range []string{"delay-pid", "delay-launcher"} {
				if err := os.Remove(filepath.Join(control.procDir, flag)); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			if _, err := reopened.Allocate(context.Background(), Batch{Resource: independentResource, Requests: [][]string{{"mem-01", "mem-02"}}}); err != nil {
				t.Fatalf("device IDs unavailable after delayed daemon cleanup: %v", err)
			}
		})
	}
}

func readMPSJournal(t *testing.T, path string) map[string]Lease {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var leases map[string]Lease
	if err := json.Unmarshal(data, &leases); err != nil {
		t.Fatal(err)
	}
	return leases
}

func TestMPSCleanupPersistsLegacyDaemonBeforeQuit(t *testing.T) {
	control := newTestControl(t, "control")
	manager, options := newIndependentManager(t, &independentMPS{})
	manager.mps = control
	ctx := context.Background()
	batch := Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}}
	leases, err := manager.Allocate(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	legacy := leases[0]
	legacy.DaemonLaunch, legacy.DaemonPID, legacy.DaemonBirth = "", 0, 0
	if err := manager.persistLease(legacy); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MPS_TEST_JOURNAL", manager.journal())
	writeMPSFixture(t, filepath.Join(control.procDir, "quit-error"), "", 0600)
	if err := manager.remove(legacy); err == nil {
		t.Fatal("fixture quit failure was ignored")
	}
	atQuit := readMPSJournal(t, filepath.Join(control.procDir, "journal-at-quit"))[legacy.Generation]
	if atQuit.Status != "retiring" || atQuit.DaemonPID != 101 || atQuit.DaemonBirth != 100 {
		t.Fatalf("quit ran without a durable daemon identity: %+v", atQuit)
	}
	if _, err := os.Stat(filepath.Join(legacy.Pipe, "control")); err != nil {
		t.Fatalf("fixture did not leave a stale control socket path: %v", err)
	}
	checkIndependentFiles(t, legacy, true)

	reused := control.processDir(101)
	if err := os.Mkdir(reused, 0700); err != nil {
		t.Fatal(err)
	}
	writeMPSFixture(t, filepath.Join(reused, "stat"), "101 (other) "+strings.Repeat("0 ", 19)+"300", 0600)
	reopened, err := Open(options, control)
	if err != nil {
		t.Fatal(err)
	}
	reopened.reconcile(ctx, independentEvidence{})
	if len(reopened.leases) != 0 {
		t.Fatal("restart could not reclaim the retired lease")
	}
	if _, err := os.Stat(reused); err != nil {
		t.Fatalf("cleanup affected an unrelated process that reused the PID: %v", err)
	}
	quits, err := os.ReadFile(filepath.Join(control.procDir, "quit"))
	if err != nil || string(quits) != "quit\n" {
		t.Fatalf("cleanup signaled the reused daemon PID: %q, %v", quits, err)
	}
	checkIndependentFiles(t, legacy, false)
}

func TestMPSLaunchFailureBeforeForkCanReleaseLease(t *testing.T) {
	control := newTestControl(t, "control")
	if err := os.Remove(control.Binary); err != nil {
		t.Fatal(err)
	}
	manager, _ := newIndependentManager(t, &independentMPS{})
	manager.mps = control
	_, err := manager.Allocate(context.Background(), Batch{Resource: independentResource, Requests: [][]string{{"mem-01"}}})
	if err == nil || len(manager.leases) != 0 {
		t.Fatalf("failed exec retained an unstarted lease: %v, %+v", err, manager.leases)
	}
}
