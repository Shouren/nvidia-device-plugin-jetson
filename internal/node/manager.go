package node

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type allocation struct {
	done   chan struct{}
	leases []Lease
	err    error
}

type Manager struct {
	options Options
	mps     MPS

	flightMu sync.Mutex
	flights  map[string]*allocation

	mu                  sync.Mutex
	leases              map[string]Lease
	trigger             chan struct{}
	slotWatcher         *slotWatcher
	verifiedMPSPlatform bool
}

func Open(options Options, mps MPS) (*Manager, error) {
	if options.HeartbeatTimeout <= 0 {
		options.HeartbeatTimeout = DefaultHeartbeatTimeout
	}
	for _, path := range []string{options.StateDir, options.PipeRoot, options.LogRoot} {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			return nil, fmt.Errorf("expected an absolute directory other than /: %q", path)
		}
		if err := os.MkdirAll(path, 0755); err != nil {
			return nil, err
		}
	}
	m := &Manager{options: options, mps: mps, leases: make(map[string]Lease), trigger: make(chan struct{}, 1), flights: make(map[string]*allocation), verifiedMPSPlatform: verifiedMPSPlatform()}
	data, err := os.ReadFile(m.journal())
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &m.leases); err != nil || m.leases == nil {
		return nil, fmt.Errorf("invalid lease journal %s", m.journal())
	}
	for generation, lease := range m.leases {
		if generation != lease.Generation || !validGeneration(generation) ||
			lease.Pipe != filepath.Join(options.PipeRoot, generation) ||
			lease.Log != filepath.Join(options.LogRoot, generation) ||
			lease.Directory != filepath.Join(options.StateDir, generation) {
			return nil, fmt.Errorf("invalid paths for lease %s", generation)
		}
	}
	for _, lease := range m.leases {
		if lease.Status == "reserved" {
			m.revokeConfirmations(lease)
		}
	}
	return m, nil
}

func validGeneration(generation string) bool {
	bytes, err := hex.DecodeString(generation)
	return err == nil && len(bytes) == 12
}

const leaseJournal = "leases.json"

func (m *Manager) journal() string { return filepath.Join(m.options.StateDir, leaseJournal) }

func (m *Manager) Allocate(ctx context.Context, batch Batch) ([]Lease, error) {
	request := Batch{Resource: batch.Resource, Requests: make([][]string, len(batch.Requests))}
	for i, ids := range batch.Requests {
		request.Requests[i] = slices.Clone(ids)
		slices.Sort(request.Requests[i])
	}
	key, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	m.flightMu.Lock()
	if existing := m.flights[string(key)]; existing != nil {
		m.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-existing.done:
			return existing.leases, existing.err
		}
	}
	pending := &allocation{done: make(chan struct{})}
	m.flights[string(key)] = pending
	m.flightMu.Unlock()

	pending.leases, pending.err = m.allocate(ctx, request)
	m.flightMu.Lock()
	delete(m.flights, string(key))
	close(pending.done)
	m.flightMu.Unlock()
	return pending.leases, pending.err
}

func (m *Manager) allocate(ctx context.Context, batch Batch) ([]Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if batch.Resource == "" || len(batch.Requests) == 0 {
		return nil, errors.New("empty resource or allocation")
	}
	if m.options.MaxServers > 0 && len(m.leases)+len(batch.Requests) > m.options.MaxServers {
		return nil, errors.New("MPS server limit reached")
	}
	occupied := make(map[string]bool)
	for _, lease := range m.leases {
		for _, id := range lease.IDs {
			occupied[id] = true
		}
	}
	created := make([]Lease, 0, len(batch.Requests))
	for _, ids := range batch.Requests {
		if len(ids) == 0 {
			return nil, errors.New("empty device list")
		}
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		for _, id := range sorted {
			if id == "" || occupied[id] {
				return nil, fmt.Errorf("device %q already reserved or invalid", id)
			}
			occupied[id] = true
		}
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, err
		}
		generation := hex.EncodeToString(random[:])
		created = append(created, Lease{
			Generation: generation, Resource: batch.Resource, IDs: sorted, LimitMiB: len(sorted),
			Pipe:      filepath.Join(m.options.PipeRoot, generation),
			Log:       filepath.Join(m.options.LogRoot, generation),
			Directory: filepath.Join(m.options.StateDir, generation),
			Status:    "creating", DaemonLaunch: daemonNotStarted,
		})
	}
	for _, lease := range created {
		m.leases[lease.Generation] = lease
	}
	if err := storeJSON(m.journal(), m.leases); err != nil {
		return nil, err
	}
	for i, lease := range created {
		if err := m.initialize(lease); err != nil {
			return nil, errors.Join(err, m.rollback(created))
		}
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, m.rollback(created))
		}
		// The daemon may outlive both the command and the Manager. Record the
		// attempt before launching so recovery will wait for its identity.
		lease.DaemonLaunch = daemonStarting
		if err := m.persistLease(lease); err != nil {
			return nil, errors.Join(err, m.rollback(created))
		}
		err := m.mps.Start(ctx, &lease)
		created[i] = lease // Cleanup also needs the identities from a partial start.
		if err != nil {
			return nil, errors.Join(err, m.rollback(created))
		}
		if lease.ServerPID <= 0 || lease.ServerBirth == 0 {
			return nil, errors.Join(errors.New("cannot reserve MPS lease without a verified server identity"), m.rollback(created))
		}
		lease.Status = "reserved"
		m.watchSlots(lease)
		created[i] = lease
	}
	for _, lease := range created {
		m.leases[lease.Generation] = lease
	}
	if err := storeJSON(m.journal(), m.leases); err != nil {
		// The journal may have reached disk. Keep the leases for reconciliation.
		return nil, err
	}
	return created, nil
}

func (m *Manager) initialize(lease Lease) error {
	for _, path := range []string{lease.Pipe, lease.Log, lease.Directory} {
		if err := os.Mkdir(path, 0755); err != nil {
			return err
		}
		if err := os.Chown(path, m.options.UID, m.options.GID); err != nil {
			return err
		}
	}
	data := make([]byte, ledgerBytes)
	binary.LittleEndian.PutUint64(data[0:8], uint64(lease.LimitMiB)*bytesPerMiB)
	binary.LittleEndian.PutUint64(data[8:16], ledgerVersion)
	bootID, namespace := confirmationClockDomain()
	copy(data[confirmationBootOffset:confirmationNSOffset], bootID[:])
	binary.LittleEndian.PutUint64(data[confirmationNSOffset:confirmationTimesOffset], namespace)
	if err := os.WriteFile(lease.Ledger(), data, 0600); err != nil {
		return err
	}
	if err := os.Chown(lease.Ledger(), m.options.UID, m.options.GID); err != nil {
		return err
	}
	if err := storeJSON(lease.Config(), struct {
		Generation string `json:"generation"`
		LimitMiB   int    `json:"limitMiB"`
	}{lease.Generation, lease.LimitMiB}); err != nil {
		return err
	}
	return os.Chown(lease.Config(), m.options.UID, m.options.GID)
}

func (m *Manager) rollback(leases []Lease) error {
	var result error
	for _, lease := range leases {
		result = errors.Join(result, m.remove(lease))
	}
	return result
}

func (m *Manager) persistLease(lease Lease) error {
	m.leases[lease.Generation] = lease
	return storeJSON(m.journal(), m.leases)
}

func (m *Manager) remove(lease Lease) error {
	ctx, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
	defer cancel()
	lease.Status = "retiring"
	prepareErr := m.mps.PrepareStop(&lease)
	if err := m.persistLease(lease); err != nil {
		return errors.Join(prepareErr, err)
	}
	if prepareErr != nil {
		return fmt.Errorf("prepare MPS cleanup for lease %s: %w", lease.Generation, prepareErr)
	}
	if err := m.mps.Stop(ctx, lease); err != nil {
		return fmt.Errorf("stop MPS lease %s: %w", lease.Generation, err)
	}
	for _, path := range []string{lease.Pipe, lease.Directory, lease.Log} {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	delete(m.leases, lease.Generation)
	if err := storeJSON(m.journal(), m.leases); err != nil {
		m.leases[lease.Generation] = lease
		return err
	}
	return nil
}

func (m *Manager) Check(ctx context.Context, resource string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	for _, lease := range m.leases {
		if lease.Status == "reserved" && lease.Resource == resource && slices.Equal(lease.IDs, sorted) {
			for _, path := range []string{lease.Config(), lease.Ledger(), m.options.HookLibrary} {
				if _, err := os.Stat(path); err != nil {
					return err
				}
			}
			var err error
			if lease.ServerPID <= 0 || lease.ServerBirth == 0 {
				err = errors.New("MPS lease has no recorded server identity")
			} else {
				err = m.mps.Check(ctx, lease)
			}
			if err != nil {
				m.revokeConfirmations(lease)
			}
			return err
		}
	}
	return errors.New("no ready lease for requested device IDs")
}

func (m *Manager) Signal() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

func (m *Manager) reconcile(ctx context.Context, evidence Evidence) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, CleanupTimeout)
	defer cancel()
	var observed uint64
	var clientBirths map[int]uint64
	var tookSnapshot bool
	for generation, lease := range m.leases {
		if lease.Status == "retiring" || lease.Status == "creating" {
			if err := m.remove(lease); err != nil {
				log.Printf("retry cleanup for %s: %v", generation, err)
			}
			continue
		}
		if lease.Status != "reserved" {
			continue
		}
		lease, ok := m.bind(ctx, evidence, lease)
		if !ok {
			continue
		}
		if !tookSnapshot {
			observed = confirmationTime()
			clientBirths = snapshotClientBirths("/proc")
			tookSnapshot = true
		}
		m.refreshLeaseClients(ctx, evidence, lease, observed, clientBirths)
		ended, err := evidence.Ended(ctx, lease)
		if err != nil || !ended {
			continue
		}
		clients, err := m.mps.Clients(ctx, lease)
		if err != nil {
			m.revokeConfirmations(lease)
			checker, ok := m.mps.(interface{ Stopped(Lease) (bool, error) })
			if !ok {
				continue
			}
			stopped, err := checker.Stopped(lease)
			if err != nil || !stopped {
				continue
			}
		}
		if len(clients) != 0 {
			continue
		}
		if err := m.remove(lease); err != nil {
			log.Printf("clean up lease %s: %v", generation, err)
		}
	}
}

func (m *Manager) bind(ctx context.Context, evidence Evidence, lease Lease) (Lease, bool) {
	if lease.Binding != nil {
		return lease, true
	}
	binding, err := evidence.Binding(ctx, lease)
	if err != nil || binding == nil {
		return lease, false
	}
	lease.Binding = binding
	m.leases[lease.Generation] = lease
	if err := storeJSON(m.journal(), m.leases); err != nil {
		log.Printf("persist lease binding %s: %v", lease.Generation, err)
		return lease, false
	}
	return lease, true
}

func (m *Manager) watchSlots(lease Lease) {
	if m.slotWatcher != nil {
		if err := m.slotWatcher.watch(lease); err != nil {
			log.Printf("watch process slot notifications for %s: %v", lease.Generation, err)
		}
	}
}

func (m *Manager) reconcileNotified(ctx context.Context, evidence Evidence, generations map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for generation := range generations {
		lease, ok := m.leases[generation]
		if !ok || lease.Status != "reserved" {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, slotQueryTimeout)
		if lease, ok := m.bind(ctx, evidence, lease); ok {
			now := confirmationTime()
			m.refreshLeaseClients(ctx, evidence, lease, now, snapshotClientBirths(procRoot))
		}
		cancel()
	}
}
