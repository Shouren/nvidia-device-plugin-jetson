package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Control struct {
	Binary string
	UID    int
	GID    int

	procDir string // Defaults to the host process filesystem.
}

func (c Control) Validate() error {
	if !filepath.IsAbs(c.Binary) {
		return fmt.Errorf("mps-control must be an absolute path: %q", c.Binary)
	}
	for _, executable := range []string{c.Binary, "nvidia-cuda-mps-server"} {
		if _, err := exec.LookPath(executable); err != nil {
			return fmt.Errorf("load MPS executable %s: %w", executable, err)
		}
	}
	if os.Geteuid() != c.UID || os.Getegid() != c.GID {
		_, err := c.credentials()
		return err
	}
	return nil
}

func (c Control) command(ctx context.Context, lease Lease, command string, args ...string) (string, error) {
	output, _, err := c.runCommand(ctx, lease, command, args...)
	return output, err
}

func (c Control) runCommand(ctx context.Context, lease Lease, command string, args ...string) (output string, started bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	// A child of the launcher can briefly keep its output descriptors open.
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader(command + "\n")
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if name != "CUDA_VISIBLE_DEVICES" && !strings.HasPrefix(name, "CUDA_MPS_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env,
		"CUDA_VISIBLE_DEVICES=0",
		"CUDA_MPS_PIPE_DIRECTORY="+lease.Pipe,
		"CUDA_MPS_LOG_DIRECTORY="+lease.Log,
	)
	if os.Geteuid() != c.UID || os.Getegid() != c.GID {
		credentials, err := c.credentials()
		if err != nil {
			return "", false, err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credentials}
	}
	var combined bytes.Buffer
	cmd.Stdout, cmd.Stderr = &combined, &combined
	if err := cmd.Start(); err != nil {
		return "", false, fmt.Errorf("launch MPS %q: %w", command, err)
	}
	err = cmd.Wait()
	text := strings.TrimSpace(combined.String())
	if err != nil {
		return text, true, fmt.Errorf("MPS %q: %w: %s", command, err, text)
	}
	if strings.Contains(strings.ToLower(text), "error") || strings.Contains(strings.ToLower(text), "failed") {
		return text, true, fmt.Errorf("MPS %q: %s", command, text)
	}
	return text, true, nil
}

func (c Control) credentials() (*syscall.Credential, error) {
	account, err := user.LookupId(strconv.Itoa(c.UID))
	if err != nil {
		return nil, fmt.Errorf("resolve MPS UID %d: %w", c.UID, err)
	}
	groupIDs, err := account.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("read MPS supplementary groups: %w", err)
	}
	groups := make([]uint32, 0, len(groupIDs))
	for _, raw := range groupIDs {
		gid, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("parse MPS group %q: %w", raw, err)
		}
		groups = append(groups, uint32(gid))
	}
	return &syscall.Credential{Uid: uint32(c.UID), Gid: uint32(c.GID), Groups: groups}, nil
}

func (c Control) processDir(pid int) string {
	root := c.procDir
	if root == "" {
		root = procRoot
	}
	return filepath.Join(root, strconv.Itoa(pid))
}

func (c Control) Start(ctx context.Context, lease *Lease) error {
	if _, started, err := c.runCommand(ctx, *lease, "", "-d"); err != nil {
		if !started {
			lease.DaemonLaunch = daemonNotStarted
		}
		return err
	}
	if err := c.captureDaemon(ctx, lease); err != nil {
		return err
	}
	limit := fmt.Sprintf("%dM", lease.LimitMiB)
	if _, err := c.command(ctx, *lease, "set_default_device_pinned_mem_limit 0 "+limit); err != nil {
		return err
	}
	if _, err := c.command(ctx, *lease, fmt.Sprintf("start_server -uid %d", c.UID)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var lastError error
	for {
		servers, err := c.pids(ctx, *lease, "get_server_list")
		switch {
		case err != nil:
			lastError = err
		case len(servers) != 1:
			lastError = fmt.Errorf("expected one MPS server, found %d", len(servers))
		default:
			if lease.ServerPID == 0 {
				lease.ServerPID = servers[0]
				birth, err := processBirth(c.processDir(lease.ServerPID))
				if err != nil {
					return fmt.Errorf("read new MPS server %d identity: %w", lease.ServerPID, err)
				}
				if birth == 0 {
					return fmt.Errorf("missing start time for new MPS server %d", lease.ServerPID)
				}
				lease.ServerBirth = birth
			} else if lease.ServerPID != servers[0] {
				return fmt.Errorf("MPS server %d was replaced during startup", lease.ServerPID)
			}
			if err := c.checkServerIdentity(*lease); err != nil {
				return err
			}
			lastError = c.readServerLimit(ctx, *lease)
			if err := c.checkServerIdentity(*lease); err != nil {
				return err
			}
			if lastError == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("MPS server did not become ready: %w", lastError)
		case <-tick.C:
		}
	}
}

func (c Control) checkServerIdentity(lease Lease) error {
	if lease.ServerPID <= 0 || lease.ServerBirth == 0 {
		return errors.New("MPS lease has no recorded server identity")
	}
	birth, err := processBirth(c.processDir(lease.ServerPID))
	if err != nil {
		return fmt.Errorf("read MPS server %d identity: %w", lease.ServerPID, err)
	}
	if birth != lease.ServerBirth {
		return fmt.Errorf("MPS server %d no longer matches the recorded process", lease.ServerPID)
	}
	return nil
}

func (c Control) readServerLimit(ctx context.Context, lease Lease) error {
	readback, err := c.command(ctx, lease, fmt.Sprintf("get_device_pinned_mem_limit %d 0", lease.ServerPID))
	if err != nil {
		return err
	}
	if readback != fmt.Sprintf("%dM", lease.LimitMiB) {
		return fmt.Errorf("unexpected MPS limit for server %d: %q", lease.ServerPID, readback)
	}
	return nil
}

func (c Control) Check(ctx context.Context, lease Lease) error {
	if err := c.checkServerIdentity(lease); err != nil {
		return err
	}
	if err := c.readServerLimit(ctx, lease); err != nil {
		return err
	}
	return c.checkServerIdentity(lease)
}

func (c Control) pids(ctx context.Context, lease Lease, command string) ([]int, error) {
	output, err := c.command(ctx, lease, command)
	if err != nil {
		return nil, err
	}
	var pids []int
	scan := bufio.NewScanner(strings.NewReader(output))
	for scan.Scan() {
		pid, err := strconv.Atoi(strings.TrimSpace(scan.Text()))
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("invalid PID in MPS response to %q: %q", command, scan.Text())
		}
		pids = append(pids, pid)
	}
	return pids, scan.Err()
}

func (c Control) Clients(ctx context.Context, lease Lease) ([]int, error) {
	if err := c.Check(ctx, lease); err != nil {
		return nil, err
	}
	return c.pids(ctx, lease, fmt.Sprintf("get_client_list %d", lease.ServerPID))
}

func daemonPID(pipe string) (int, error) {
	raw, err := os.ReadFile(filepath.Join(pipe, "nvidia-cuda-mps-control.pid"))
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid MPS daemon PID file in %s", pipe)
	}
	return pid, nil
}

func (c Control) identifyDaemon(lease *Lease, pid int) error {
	process := c.processDir(pid)
	birth, err := processBirth(process)
	if err != nil {
		return err
	}
	configured, err := os.Stat(c.Binary)
	if err != nil {
		return err
	}
	actual, err := os.Stat(filepath.Join(process, "exe"))
	if err != nil {
		return err
	}
	if !os.SameFile(actual, configured) {
		return fmt.Errorf("MPS daemon PID %d does not match configured control %s", pid, c.Binary)
	}
	current, err := processBirth(process)
	if err != nil {
		return err
	}
	if birth == 0 || current != birth {
		return fmt.Errorf("MPS daemon PID %d changed during identity verification", pid)
	}
	lease.DaemonPID, lease.DaemonBirth = pid, birth
	return nil
}

func (c Control) captureDaemon(ctx context.Context, lease *Lease) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		pid, err := daemonPID(lease.Pipe)
		if err == nil {
			if err := c.identifyDaemon(lease, pid); err != nil {
				return fmt.Errorf("verify new MPS daemon PID %d: %w", pid, err)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("MPS daemon PID file did not appear: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (c Control) PrepareStop(lease *Lease) error {
	if lease.DaemonPID != 0 || lease.DaemonBirth != 0 || lease.DaemonLaunch == daemonNotStarted || lease.DaemonLaunch == daemonExited {
		return nil
	}
	pid, err := daemonPID(lease.Pipe)
	if errors.Is(err, os.ErrNotExist) {
		return nil // The persisted launch state determines whether absence is conclusive.
	}
	if err != nil {
		return err
	}
	if err := c.identifyDaemon(lease, pid); err != nil {
		if !hostProcessGoneAt(c.processDir(pid), 0) {
			return fmt.Errorf("verify MPS daemon PID %d: %w", pid, err)
		}
		// The PID file identifies the launch attempt and its process is gone.
		lease.DaemonLaunch = daemonExited
	}
	return nil
}

func (c Control) daemonStopped(lease Lease) (bool, error) {
	if lease.DaemonPID == 0 && lease.DaemonBirth == 0 {
		switch lease.DaemonLaunch {
		case daemonNotStarted, daemonExited:
			return true, nil
		}
	}
	pid, err := daemonPID(lease.Pipe)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if lease.DaemonPID > 0 && lease.DaemonBirth != 0 {
		if pid != 0 && pid != lease.DaemonPID {
			return false, fmt.Errorf("MPS daemon PID file changed for lease %s", lease.Generation)
		}
		return hostProcessGoneAt(c.processDir(lease.DaemonPID), lease.DaemonBirth), nil
	}
	if lease.DaemonPID != 0 || lease.DaemonBirth != 0 {
		return false, fmt.Errorf("incomplete daemon identity for lease %s", lease.Generation)
	}
	if pid != 0 {
		return false, fmt.Errorf("MPS daemon PID %d has no persisted identity for lease %s", pid, lease.Generation)
	}
	if lease.DaemonLaunch == daemonStarting {
		return false, fmt.Errorf("MPS daemon startup is unconfirmed for lease %s", lease.Generation)
	}
	// An older journal without launch metadata may describe an interrupted start.
	if _, err := os.Lstat(lease.Pipe); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("cannot verify MPS daemon for legacy lease %s without a PID", lease.Generation)
	}
	return true, nil
}

func (c Control) Stopped(lease Lease) (bool, error) {
	if err := c.PrepareStop(&lease); err != nil {
		return false, err
	}
	return c.stopped(lease)
}

func (c Control) serverStopped(lease Lease) bool {
	// A Server with no verified birth needs positive evidence the PID is gone.
	return lease.ServerPID == 0 || hostProcessGoneAt(c.processDir(lease.ServerPID), lease.ServerBirth)
}

func (c Control) stopped(lease Lease) (bool, error) {
	exited, err := c.daemonStopped(lease)
	return exited && c.serverStopped(lease), err
}

func (c Control) Stop(ctx context.Context, lease Lease) error {
	exited, err := c.daemonStopped(lease)
	if err != nil {
		return err
	}
	if exited {
		if !c.serverStopped(lease) {
			return fmt.Errorf("MPS Server %d remains after daemon exit", lease.ServerPID)
		}
		return nil
	}
	if _, err := c.command(ctx, lease, "quit"); err != nil {
		return err
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		done, err := c.stopped(lease)
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
