package node

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
)

func verifiedMPSPlatform() bool {
	compatible, err := os.ReadFile("/proc/device-tree/compatible")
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

func (m *Manager) refreshConfirmations(ctx context.Context, lease Lease, observed uint64, births map[int]uint64) {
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
	}
}

func (m *Manager) revokeConfirmations(lease Lease) {
	if err := m.revokeLedger(lease); err != nil {
		log.Printf("revoke MPS confirmation for %s: %v", lease.Generation, err)
	}
}
