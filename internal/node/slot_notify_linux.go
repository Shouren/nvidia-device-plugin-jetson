//go:build linux

package node

import (
	"encoding/binary"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

type slotWatcher struct {
	file    *os.File
	wake    chan struct{}
	mu      sync.Mutex
	leases  map[int32]string
	pending map[string]bool
}

func newSlotWatcher() (*slotWatcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	watcher := &slotWatcher{file: os.NewFile(uintptr(fd), "ledger notifications"), wake: make(chan struct{}, 1),
		leases: make(map[int32]string), pending: make(map[string]bool)}
	go watcher.read()
	return watcher, nil
}

func (w *slotWatcher) watch(lease Lease) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	raw, err := w.file.SyscallConn()
	if err != nil {
		return err
	}
	var watchErr error
	if err := raw.Control(func(fd uintptr) {
		var wd int
		wd, watchErr = unix.InotifyAddWatch(int(fd), lease.Ledger(), unix.IN_ATTRIB|unix.IN_DONT_FOLLOW)
		if watchErr == nil {
			w.leases[int32(wd)] = lease.Generation
		}
	}); err != nil {
		return err
	}
	return watchErr
}

func (w *slotWatcher) read() {
	var buffer [4096]byte
	for {
		n, err := w.file.Read(buffer[:])
		if err != nil {
			return
		}
		w.mu.Lock()
		wasEmpty := len(w.pending) == 0
		for offset := 0; offset+unix.SizeofInotifyEvent <= n; {
			event := buffer[offset:n]
			wd := int32(binary.NativeEndian.Uint32(event[:4]))
			mask := binary.NativeEndian.Uint32(event[4:8])
			offset += unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(event[12:16]))
			if mask&unix.IN_Q_OVERFLOW != 0 {
				for _, generation := range w.leases {
					w.pending[generation] = true
				}
			}
			generation, ok := w.leases[wd]
			if ok && mask&unix.IN_ATTRIB != 0 {
				w.pending[generation] = true
			}
			if mask&unix.IN_IGNORED != 0 {
				delete(w.leases, wd)
			}
		}
		if wasEmpty && len(w.pending) > 0 {
			select {
			case w.wake <- struct{}{}:
			default:
			}
		}
		w.mu.Unlock()
	}
}

func (w *slotWatcher) take() map[string]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	pending := w.pending
	w.pending = make(map[string]bool)
	return pending
}

func (w *slotWatcher) close() { w.file.Close() }
