package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Options struct {
	StateDir         string
	PipeRoot         string
	LogRoot          string
	HookLibrary      string
	UID              int
	GID              int
	MaxServers       int
	HeartbeatTimeout time.Duration
}

type daemonLaunch string

const (
	daemonNotStarted daemonLaunch = "not-started"
	daemonStarting   daemonLaunch = "starting"
	daemonExited     daemonLaunch = "exited"
)

type Lease struct {
	Generation   string       `json:"generation"`
	Resource     string       `json:"resource"`
	IDs          []string     `json:"ids"`
	LimitMiB     int          `json:"limitMiB"`
	Pipe         string       `json:"pipe"`
	Log          string       `json:"log"`
	Directory    string       `json:"directory"`
	Status       string       `json:"status"`
	DaemonLaunch daemonLaunch `json:"daemonLaunch,omitempty"`
	DaemonPID    int          `json:"daemonPID,omitempty"`
	DaemonBirth  uint64       `json:"daemonBirth,omitempty"`
	ServerPID    int          `json:"serverPID"`
	ServerBirth  uint64       `json:"serverBirth,omitempty"`
	Binding      *Binding     `json:"binding,omitempty"`
}

type Binding struct {
	Namespace     string `json:"namespace"`
	PodName       string `json:"podName"`
	PodUID        string `json:"podUID"`
	ContainerName string `json:"containerName"`
}

type Batch struct {
	Resource string     `json:"resource"`
	Requests [][]string `json:"requests"`
}

type MPS interface {
	// Start records process identities on the lease, including on partial failure.
	Start(context.Context, *Lease) error
	Check(context.Context, Lease) error
	Clients(context.Context, Lease) ([]int, error)
	// PrepareStop recovers a missing daemon identity without signaling any process.
	PrepareStop(*Lease) error
	Stop(context.Context, Lease) error
}

const (
	ledgerRecords                    = 64
	ledgerHeaderBytes                = 16
	ledgerRecordBytes                = 64
	legacyLedgerVersion              = 1
	confirmationLedgerVersion        = 2
	ledgerVersion                    = 3
	legacyLedgerBytes                = ledgerHeaderBytes + ledgerRecords*ledgerRecordBytes
	confirmationBootOffset           = legacyLedgerBytes
	confirmationNSOffset             = confirmationBootOffset + 16
	confirmationTimesOffset          = confirmationNSOffset + 8
	confirmationLedgerBytes          = confirmationTimesOffset + ledgerRecords*8
	ledgerBytes                      = confirmationLedgerBytes + ledgerRecords
	slotReapSafe                     = 1
	confirmationLifetime             = 35 * time.Second
	bytesPerMiB               uint64 = 1 << 20
)

func (l Lease) Ledger() string { return filepath.Join(l.Directory, "ledger") }
func (l Lease) Config() string { return filepath.Join(l.Directory, "config.json") }

func storeJSON(path string, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(payload); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir.Name(), err)
	}
	return nil
}

// Signals only wake a reconciliation. Evidence must be collected from the
// node before a lease can be released.
type PodSignal struct {
	PodUID      string `json:"podUID"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Terminating bool   `json:"terminating"`
	Deleted     bool   `json:"deleted"`
}

type Evidence interface {
	Binding(context.Context, Lease) (*Binding, error)
	Ended(context.Context, Lease) (bool, error)
}

const CleanupTimeout = 12 * time.Second
