package node

import (
	"bytes"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const stateLock = ".manager.lock"

func LockState(dir string) (*os.File, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return nil, fmt.Errorf("state-dir must be an absolute directory other than /: %q", dir)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, stateLock), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("lock node state %s: %w", dir, err)
	}
	return file, nil
}

func InstallHook(source, destination, stateDir string) error {
	if !filepath.IsAbs(destination) || filepath.Clean(filepath.Dir(destination)) == "/" {
		return fmt.Errorf("hook-library must have a dedicated absolute parent directory: %q", destination)
	}
	lock, err := LockState(stateDir)
	if err != nil {
		return err
	}
	defer lock.Close()

	binary, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read bundled Hook: %w", err)
	}
	parsed, err := elf.NewFile(bytes.NewReader(binary))
	if err != nil {
		return fmt.Errorf("read bundled Hook ELF header: %w", err)
	}
	if parsed.Class != elf.ELFCLASS64 || parsed.Data != elf.ELFDATA2LSB ||
		parsed.Machine != elf.EM_AARCH64 || parsed.Type != elf.ET_DYN {
		return errors.New("bundled Hook must be an arm64 ELF shared object")
	}

	target, err := os.Lstat(destination)
	if err == nil {
		if !target.Mode().IsRegular() {
			return fmt.Errorf("Hook destination is not a regular file: %s", destination)
		}
		current, err := os.ReadFile(destination)
		if err != nil {
			return fmt.Errorf("read installed Hook: %w", err)
		}
		if bytes.Equal(current, binary) && target.Mode().Perm() == 0644 {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := emptyHookState(stateDir); err != nil {
		return fmt.Errorf("keep installed Hook until node state is drained: %w", err)
	}

	dir, err := os.Open(filepath.Dir(destination))
	if err != nil {
		return fmt.Errorf("open Hook installation directory: %w", err)
	}
	defer dir.Close()
	temp, err := os.CreateTemp(dir.Name(), ".hook-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := temp.Chmod(0644); err != nil {
		return err
	}
	if _, err := temp.Write(binary); err != nil {
		return err
	}
	staged, err := os.ReadFile(temp.Name())
	if err != nil {
		return err
	}
	mode, err := temp.Stat()
	if err != nil {
		return err
	}
	if !bytes.Equal(staged, binary) || mode.Mode().Perm() != 0644 {
		return errors.New("staged Hook content or permissions differ")
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), destination); err != nil {
		return fmt.Errorf("replace installed Hook: %w", err)
	}
	return dir.Sync()
}

func emptyHookState(stateDir string) error {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case stateLock:
			continue
		case leaseJournal:
			if !entry.Type().IsRegular() {
				return errors.New("lease journal is not a regular file")
			}
			document, err := os.ReadFile(filepath.Join(stateDir, leaseJournal))
			if err != nil {
				return err
			}
			var leases map[string]json.RawMessage
			if err := json.Unmarshal(document, &leases); err != nil || leases == nil {
				return errors.New("lease journal could not be verified")
			}
			if len(leases) != 0 {
				return errors.New("lease journal contains existing allocations")
			}
		default:
			return fmt.Errorf("unreconciled state entry %s", entry.Name())
		}
	}
	return nil
}
