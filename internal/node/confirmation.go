package node

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func verifiedMPSPlatform() bool {
	compatible, err := os.ReadFile("/proc/device-tree/compatible")
	if err != nil {
		// OCI runtimes can mask /sys/firmware. The Chart exposes only this
		// read-only node file so the Manager can still verify Tegra identity.
		compatible, err = os.ReadFile("/etc/jetson-gpumem/tegra-compatible")
	}
	if err != nil || !bytes.Contains(compatible, []byte("nvidia,tegra234\x00")) {
		return false
	}
	gpus, err := os.ReadDir("/dev/nvgpu")
	if err != nil || len(gpus) != 1 || gpus[0].Name() != "igpu0" {
		return false
	}
	// Orin can expose /dev/nvidia0 for its integrated GPU. Check for PCI
	// display-class devices before assuming MPS ordinal 0 is the sole iGPU.
	pci, err := os.ReadDir("/sys/bus/pci/devices")
	if err != nil {
		return false
	}
	for _, device := range pci {
		class, err := os.ReadFile(filepath.Join("/sys/bus/pci/devices", device.Name(), "class"))
		if err != nil || !bytes.HasPrefix(class, []byte("0x")) || len(class) != 9 ||
			bytes.HasPrefix(class, []byte("0x03")) {
			return false
		}
	}
	return true
}

func serverBirth(pid int) uint64 {
	birth, _ := processBirth(filepath.Join("/proc", strconv.Itoa(pid)))
	return birth
}

func snapshotClientBirths(procRoot string) map[int]uint64 {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	births := make(map[int]uint64)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		if birth, err := processBirth(filepath.Join(procRoot, entry.Name())); err == nil && birth != 0 {
			births[pid] = birth
		}
	}
	return births
}

const slotQueryTimeout = time.Second

func (m *Manager) refreshLeaseClients(ctx context.Context, evidence Evidence, lease Lease, observed uint64, births map[int]uint64) {
	scopeEvidence, _ := evidence.(processScopeEvidence)
	var scope processScope
	var live map[[2]uint64]bool
	var candidates []slotCandidate
	var info os.FileInfo
	if scopeEvidence != nil {
		candidates, info, _ = snapshotUnmapped(lease)
		if len(candidates) > 0 {
			var err error
			scope, err = scopeEvidence.processScope(ctx, lease, info)
			if err == nil {
				live, _ = liveScopedProcesses(procRoot, scope)
			}
		}
	}
	// Check client detachment after taking the process census. A worker
	// can attach and exit between an earlier query and the census.
	before := serverBirth(lease.ServerPID)
	clients, err := m.mps.Clients(ctx, lease)
	if err != nil || ctx.Err() != nil {
		m.revokeConfirmations(lease)
		return
	}
	if lease.ServerBirth != 0 && (before != lease.ServerBirth || serverBirth(lease.ServerPID) != before) {
		m.revokeConfirmations(lease)
		return
	}
	if !m.verifiedMPSPlatform || before == 0 || lease.ServerBirth == 0 {
		observed = 0
	}
	if err := m.updateClients(lease, clients, observed, births); err != nil {
		log.Printf("update MPS confirmation for %s: %v", lease.Generation, err)
		m.revokeConfirmations(lease)
		return
	}
	if len(candidates) == 0 || live == nil || before == 0 || before != lease.ServerBirth {
		return
	}
	for _, pid := range clients {
		key, ok := clientIdentity(procRoot, pid, births[pid], info)
		if !ok {
			return // A client with unknown identity could still own a candidate slot.
		}
		live[key] = true
	}
	count, err := reclaimSlots(lease, info, scope, candidates, live, func() bool {
		return ctx.Err() == nil && serverBirth(lease.ServerPID) == before
	})
	if err != nil {
		log.Printf("reclaim process slots for %s: %v", lease.Generation, err)
	} else if count > 0 {
		log.Printf("reclaimed %d process slots for %s", count, lease.Generation)
	}
}

func (m *Manager) revokeConfirmations(lease Lease) {
	if err := m.revokeLedger(lease); err != nil {
		log.Printf("revoke MPS confirmation for %s: %v", lease.Generation, err)
	}
}
