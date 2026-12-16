package node

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Control struct {
	Binary string
	UID    int
	GID    int
}

func (c Control) command(ctx context.Context, lease Lease, command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, args...)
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
			return "", err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credentials}
	}
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("MPS %q: %w: %s", command, err, text)
	}
	if strings.Contains(strings.ToLower(text), "error") || strings.Contains(strings.ToLower(text), "failed") {
		return text, fmt.Errorf("MPS %q: %s", command, text)
	}
	return text, nil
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

func (c Control) Start(ctx context.Context, lease Lease) (int, error) {
	if _, err := c.command(ctx, lease, "", "-d"); err != nil {
		return 0, err
	}
	limit := fmt.Sprintf("%dM", lease.LimitMiB)
	if _, err := c.command(ctx, lease, "set_default_device_pinned_mem_limit 0 "+limit); err != nil {
		return 0, err
	}
	if _, err := c.command(ctx, lease, fmt.Sprintf("start_server -uid %d", c.UID)); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var lastError error
	for {
		servers, err := c.pids(ctx, lease, "get_server_list")
		switch {
		case err != nil:
			lastError = err
		case len(servers) != 1:
			lastError = fmt.Errorf("expected one MPS server, found %d", len(servers))
		default:
			lease.ServerPID = servers[0]
			lastError = c.Check(ctx, lease)
			if lastError == nil {
				return lease.ServerPID, nil
			}
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("MPS server did not become ready: %w", lastError)
		case <-tick.C:
		}
	}
}

func (c Control) Check(ctx context.Context, lease Lease) error {
	readback, err := c.command(ctx, lease, fmt.Sprintf("get_device_pinned_mem_limit %d 0", lease.ServerPID))
	if err != nil {
		return err
	}
	if readback != fmt.Sprintf("%dM", lease.LimitMiB) {
		return fmt.Errorf("unexpected MPS limit for server %d: %q", lease.ServerPID, readback)
	}
	return nil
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

func (c Control) Stop(ctx context.Context, lease Lease) error {
	stopped := func() (bool, error) {
		if runtime.GOOS != "linux" {
			_, err := os.Lstat(filepath.Join(lease.Pipe, "control"))
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, err
		}
		// Legacy Tegra MPS leaves the Unix socket behind after quit.
		// Its daemon removes the PID file as part of shutdown.
		_, err := os.Stat(filepath.Join(lease.Pipe, "nvidia-cuda-mps-control.pid"))
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if lease.ServerPID == 0 {
			return true, nil
		}
		command, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(lease.ServerPID), "cmdline"))
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		executable, _, _ := strings.Cut(string(command), "\x00")
		return filepath.Base(executable) != "nvidia-cuda-mps-server", nil
	}
	done, err := stopped()
	if done || err != nil {
		return err
	}
	if _, err := c.command(ctx, lease, "quit"); err != nil {
		return err
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		done, err := stopped()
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
