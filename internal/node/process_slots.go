package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const procRoot = "/proc"
const containerLedger = "root/run/jetson-gpumem/ledger"

type slotCandidate struct {
	index     int
	key       [2]uint64
	heartbeat uint64
}

func slotCanReap(data []byte, index int) bool {
	return len(data) != ledgerBytes || data[confirmationLedgerBytes+index] == slotReapSafe
}

func unmappedSlot(data []byte, index int) slotCandidate {
	start := ledgerHeaderBytes + index*ledgerRecordBytes
	record := data[start : start+ledgerRecordBytes]
	if !slotCanReap(data, index) || binary.LittleEndian.Uint64(record[24:32]) != 0 ||
		binary.LittleEndian.Uint64(record[32:40]) != 0 || binary.LittleEndian.Uint64(record[40:48]) != 0 ||
		binary.LittleEndian.Uint64(record[56:64]) != 0 {
		return slotCandidate{}
	}
	return slotCandidate{index: index, heartbeat: binary.LittleEndian.Uint64(record[16:24]),
		key: [2]uint64{binary.LittleEndian.Uint64(record[:8]), binary.LittleEndian.Uint64(record[8:16])}}
}

func snapshotUnmapped(lease Lease) ([]slotCandidate, os.FileInfo, error) {
	file, err := os.OpenFile(lease.Ledger(), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() != ledgerBytes {
		return nil, nil, err
	}
	data, err := lockLedger(file)
	if err != nil {
		return nil, nil, err
	}
	var candidates []slotCandidate
	for index := 0; index < ledgerRecords; index++ {
		if candidate := unmappedSlot(data, index); candidate.key[0] != 0 && candidate.key[1] != 0 {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, info, nil
}

type processCgroup struct{ controller, path string }

func readProcessCgroup(proc string) (processCgroup, error) {
	raw, err := os.ReadFile(filepath.Join(proc, "cgroup"))
	if err != nil {
		return processCgroup{}, err
	}
	var fallback processCgroup
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 || !filepath.IsAbs(fields[2]) {
			continue
		}
		if fields[0] == "0" && fields[1] == "" {
			return processCgroup{path: fields[2]}, nil
		}
		for _, controller := range strings.Split(fields[1], ",") {
			if controller == "pids" {
				fallback = processCgroup{controller: controller, path: fields[2]}
			}
		}
	}
	if fallback.path == "" {
		return processCgroup{}, fmt.Errorf("no process cgroup for %s", proc)
	}
	return fallback, nil
}

func (group processCgroup) contains(member processCgroup) bool {
	return group.controller == member.controller &&
		(group.path == member.path || strings.HasPrefix(member.path, group.path+"/"))
}

type processScope struct {
	init      string
	birth     uint64
	group     processCgroup
	namespace os.FileInfo
}

func inspectScope(proc, containerID string, ledger os.FileInfo) (processScope, error) {
	birth, err := processBirth(proc)
	if err != nil {
		return processScope{}, err
	}
	group, err := readProcessCgroup(proc)
	if err != nil {
		return processScope{}, err
	}
	if name := filepath.Base(group.path); containerID == "" || (name != containerID && name != "cri-containerd-"+containerID+".scope") {
		return processScope{}, fmt.Errorf("cgroup %s does not identify container %s", group.path, containerID)
	}
	namespace, err := os.Stat(filepath.Join(proc, "ns/pid"))
	if err != nil {
		return processScope{}, err
	}
	scope := processScope{init: proc, birth: birth, group: group, namespace: namespace}
	if !scope.current(ledger) {
		return processScope{}, errors.New("container process or ledger changed")
	}
	return scope, nil
}

func (scope processScope) current(ledger os.FileInfo) bool {
	group, err := readProcessCgroup(scope.init)
	if err != nil || group != scope.group {
		return false
	}
	namespace, err := os.Stat(filepath.Join(scope.init, "ns/pid"))
	if err != nil || !os.SameFile(namespace, scope.namespace) {
		return false
	}
	mount, err := os.Stat(filepath.Join(scope.init, containerLedger))
	if err != nil || !os.SameFile(mount, ledger) {
		return false
	}
	birth, err := processBirth(scope.init)
	return err == nil && birth == scope.birth
}

type processScopeEvidence interface {
	processScope(context.Context, Lease, os.FileInfo) (processScope, error)
}

func (e RuntimeEvidence) processScope(ctx context.Context, lease Lease, ledger os.FileInfo) (processScope, error) {
	if lease.Binding == nil {
		return processScope{}, errors.New("lease has no verified runtime binding")
	}
	containers, err := e.containers(ctx, *lease.Binding)
	if err != nil {
		return processScope{}, err
	}
	var result processScope
	for _, container := range containers {
		if container.State == runtimeapi.ContainerState_CONTAINER_EXITED {
			continue
		}
		response, err := e.Runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{ContainerId: container.Id, Verbose: true})
		if err != nil {
			return processScope{}, err
		}
		status := response.GetStatus()
		if status == nil || status.Id != container.Id {
			return processScope{}, errors.New("container status identity unavailable")
		}
		mounted := false
		for _, mount := range status.Mounts {
			if mount.HostPath == lease.Ledger() && mount.ContainerPath == "/run/jetson-gpumem/ledger" {
				mounted = true
				break
			}
		}
		if !mounted {
			continue
		}
		if result.init != "" || status.State != runtimeapi.ContainerState_CONTAINER_RUNNING {
			return processScope{}, errors.New("lease does not have one running container instance")
		}
		var detail struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal([]byte(response.Info["info"]), &detail); err != nil || detail.PID <= 0 {
			return processScope{}, errors.New("containerd did not report the running container PID")
		}
		result, err = inspectScope(filepath.Join(procRoot, strconv.Itoa(detail.PID)), status.Id, ledger)
		if err != nil {
			return processScope{}, err
		}
	}
	if result.init == "" {
		return processScope{}, errors.New("no running container instance mounts the ledger")
	}
	return result, nil
}

func liveScopedProcesses(root string, scope processScope) (map[[2]uint64]bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	nodeClock, err := os.Stat(filepath.Join(root, "self/ns/time"))
	if err != nil {
		return nil, err
	}
	live := make(map[[2]uint64]bool)
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil || !entry.IsDir() {
			continue
		}
		proc := filepath.Join(root, entry.Name())
		key, err := scopedProcess(proc, scope.group, nodeClock)
		if err != nil {
			return nil, err
		}
		if key[0] != 0 {
			live[key] = true
		}
	}
	return live, nil
}

func scopedProcess(proc string, scope processCgroup, nodeClock os.FileInfo) ([2]uint64, error) {
	var none [2]uint64
	birth, err := processBirth(proc)
	if err != nil {
		return none, incompleteProcess(proc, 0, err)
	}
	group, err := readProcessCgroup(proc)
	if err != nil {
		return none, incompleteProcess(proc, birth, err)
	}
	if !scope.contains(group) {
		return none, nil
	}
	key, err := processKey(proc)
	if err != nil {
		return none, incompleteProcess(proc, birth, err)
	}
	if key[1] != birth {
		return none, nil // The original identity was replaced during the census.
	}
	if birth == 0 {
		return none, fmt.Errorf("missing startup time for scoped process %s", proc)
	}
	clock, err := os.Stat(filepath.Join(proc, "ns/time"))
	if err != nil {
		return none, incompleteProcess(proc, birth, err)
	}
	current, err := processBirth(proc)
	if err != nil {
		return none, incompleteProcess(proc, birth, err)
	}
	if current != birth {
		return none, nil
	}
	if !os.SameFile(nodeClock, clock) {
		// Start times from different time namespaces are incomparable.
		key[1] = 0
	}
	return key, nil
}

func incompleteProcess(proc string, birth uint64, cause error) error {
	if hostProcessGoneAt(proc, birth) {
		return nil
	}
	return fmt.Errorf("incomplete process identity for %s: %w", proc, cause)
}

func hostProcessGoneAt(proc string, birth uint64) bool {
	if _, err := os.Stat(proc); os.IsNotExist(err) {
		return true
	}
	if birth == 0 {
		return false
	}
	actual, err := processBirth(proc)
	return err == nil && actual != 0 && actual != birth
}

func reclaimSlots(lease Lease, info os.FileInfo, scope processScope, candidates []slotCandidate,
	live map[[2]uint64]bool, serverIsCurrent func() bool) (int, error) {
	file, err := os.OpenFile(lease.Ledger(), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(current, info) {
		return 0, err
	}
	data, err := lockLedger(file)
	if err != nil {
		return 0, err
	}
	if len(data) != ledgerBytes || !scope.current(info) || !serverIsCurrent() {
		return 0, nil
	}
	count := 0
	for _, candidate := range candidates {
		if live[candidate.key] || live[[2]uint64{candidate.key[0], 0}] || unmappedSlot(data, candidate.index) != candidate {
			continue
		}
		start := ledgerHeaderBytes + candidate.index*ledgerRecordBytes
		stamp := confirmationTimesOffset + candidate.index*8
		clear(data[start : start+ledgerRecordBytes])
		clear(data[stamp : stamp+8])
		data[confirmationLedgerBytes+candidate.index] = 0
		count++
	}
	if count == 0 {
		return 0, nil
	}
	return count, writeClientState(file, data)
}
