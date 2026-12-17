//go:build !linux

package node

type slotWatcher struct{ wake chan struct{} }

func newSlotWatcher() (*slotWatcher, error) { return nil, nil }
func (*slotWatcher) watch(Lease) error      { return nil }
func (*slotWatcher) take() map[string]bool  { return nil }
func (*slotWatcher) close()                 {}
