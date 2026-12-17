//go:build !linux

package node

func confirmationTime() uint64 { return 0 }

func confirmationClockDomain() ([16]byte, uint64) { return [16]byte{}, 0 }
