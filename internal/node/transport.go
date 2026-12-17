package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func ListenUnix(path string, mode os.FileMode) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	// A successful connection indicates an existing owner. Only replace a
	// socket left behind by a stopped instance.
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		conn.Close()
		return nil, fmt.Errorf("socket already serving: %s", path)
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSocket == 0 || !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("refusing to replace socket %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func (m *Manager) Serve(ctx context.Context, listener net.Listener, evidence Evidence) error {
	watcher, err := newSlotWatcher()
	if err != nil {
		log.Printf("start process slot notifications: %v", err)
	}
	var wake <-chan struct{}
	if watcher != nil {
		defer watcher.close()
		m.mu.Lock()
		m.slotWatcher = watcher
		wake = watcher.wake
		for _, lease := range m.leases {
			if lease.Status == "reserved" {
				m.watchSlots(lease)
			}
		}
		m.mu.Unlock()
	}
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				// Let normal exits leave /proc and merge bursts of notifications.
				select {
				case <-ctx.Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
				m.reconcileNotified(ctx, evidence, watcher.take())
			case <-ticker.C:
				m.reconcile(ctx, evidence)
			case <-m.trigger:
				m.reconcile(ctx, evidence)
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /allocate", func(w http.ResponseWriter, r *http.Request) {
		var batch Batch
		if !decode(w, r, &batch) {
			return
		}
		leases, err := m.Allocate(r.Context(), batch)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(leases)
	})
	mux.HandleFunc("POST /check", func(w http.ResponseWriter, r *http.Request) {
		var batch Batch
		if !decode(w, r, &batch) {
			return
		}
		if len(batch.Requests) != 1 {
			http.Error(w, "expected one device list", http.StatusBadRequest)
			return
		}
		if err := m.Check(r.Context(), batch.Resource, batch.Requests[0]); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /pod-signal", func(w http.ResponseWriter, r *http.Request) {
		var signal PodSignal
		if !decode(w, r, &signal) {
			return
		}
		m.Signal()
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
		defer cancel()
		server.Shutdown(stop)
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

type Client struct{ http *http.Client }

func NewClient(socket string) *Client {
	var dialer net.Dialer
	return &Client{http: &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
		},
	}}
}

func (c *Client) Allocate(ctx context.Context, batch Batch) ([]Lease, error) {
	var leases []Lease
	err := c.post(ctx, "/allocate", batch, &leases)
	return leases, err
}

func (c *Client) Check(ctx context.Context, resource string, ids []string) error {
	return c.post(ctx, "/check", Batch{Resource: resource, Requests: [][]string{ids}}, nil)
}

func (c *Client) Signal(ctx context.Context, signal PodSignal) error {
	return c.post(ctx, "/pod-signal", signal, nil)
}

func (c *Client) post(ctx context.Context, path string, value, reply any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://node"+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		message, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("node manager %s: %s", res.Status, string(message))
	}
	if reply != nil {
		return json.NewDecoder(res.Body).Decode(reply)
	}
	return nil
}
