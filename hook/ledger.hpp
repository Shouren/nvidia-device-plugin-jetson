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

// v2 extends the v1 ledger. Existing leases keep their original mapping size.
struct ConfirmedLedger {
    Ledger usage;
    uint8_t boot_id[16];
    uint64_t time_namespace;
    uint64_t observations[64];
};

static_assert(offsetof(ConfirmedLedger, boot_id) == 4112);
static_assert(offsetof(ConfirmedLedger, time_namespace) == 4128);
static_assert(offsetof(ConfirmedLedger, observations) == 4136);
static_assert(sizeof(ConfirmedLedger) == 4648);


// v3 tracks which process slots can be considered for zero-balance reaping.
constexpr uint8_t slot_reap_safe = 1;
constexpr uint8_t slot_backing_pending = 2;
struct ReclaimableLedger {
    ConfirmedLedger confirmed;
    uint8_t reap_safe[64];
};

static_assert(offsetof(ReclaimableLedger, reap_safe) == 4648);
static_assert(sizeof(ReclaimableLedger) == 4712);
