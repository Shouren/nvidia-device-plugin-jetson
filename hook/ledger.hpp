#pragma once

#include <cstddef>
#include <cstdint>

// Kept in sync with internal/node/types.go and internal/node/ledger.go.
// Fields are little-endian on the supported Linux arm64 target.
struct ProcessUsage {
    uint64_t pid;
    uint64_t birth;
    uint64_t heartbeat;
    uint64_t committed;
    uint64_t pending;
    uint64_t managed;
    uint64_t calibration;
    uint64_t mps_host_pid; // Top bit set after the observed client disconnects.
};

struct Ledger {
    uint64_t limit;
    uint64_t version;
    ProcessUsage processes[64];
};

static_assert(sizeof(ProcessUsage) == 64);
static_assert(offsetof(ProcessUsage, mps_host_pid) == 56);
static_assert(offsetof(Ledger, processes) == 16);
static_assert(sizeof(Ledger) == 4112);
