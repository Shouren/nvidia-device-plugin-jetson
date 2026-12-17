#include <atomic>
#include <cassert>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fcntl.h>
#include <functional>
#include <iostream>
#include <mutex>
#include <set>
#include <string>
#include <sys/file.h>
#include <sys/wait.h>
#include <thread>
#include <unistd.h>
#include <vector>

#ifndef JETSON_QUOTA_HOOK_TESTING
#define JETSON_QUOTA_HOOK_TESTING
#endif

#include "quota.cpp"

namespace {

constexpr uint64_t kTestBirthTime = 12345;
constexpr int kChangeRelease = static_cast<int>(Change::release);
const CUcontext kCtxA = reinterpret_cast<CUcontext>(0xA001);
const CUcontext kCtxB = reinterpret_cast<CUcontext>(0xB002);
const CUstream kStream1 = reinterpret_cast<CUstream>(0x1111);
const CUstream kStream2 = reinterpret_cast<CUstream>(0x2222);

struct MockDriver {
    std::mutex mu;
    CUdeviceptr next_ptr = 0x100000;
    bool fixed_ptr_mode = true;
    CUdeviceptr fixed_ptr = 0x200000;

    CUresult alloc_rc = CUDA_SUCCESS;
    CUresult free_rc = CUDA_SUCCESS;
    CUresult async_free_rc = CUDA_SUCCESS;
    CUresult sync_rc = CUDA_SUCCESS;

    bool ctx_entry_missing = false;
    CUresult ctx_rc = CUDA_SUCCESS;
    CUcontext ctx_value = kCtxA;
    CUcontext ctx_error_output = kCtxA;

    std::atomic<int> alloc_calls{0};
    std::atomic<int> free_calls{0};
    std::atomic<int> async_free_calls{0};
    std::atomic<int> sync_calls{0};
    std::atomic<int> ctx_calls{0};

    std::function<void()> on_sync_enter;
    std::function<bool(size_t, bool, int, const AdmissionDeadline*, CUresult*)> update_hook;
} g_mock;

CUresult mock_cuCtxGetCurrent(CUcontext* out) {
    ++g_mock.ctx_calls;
    std::lock_guard<std::mutex> lock(g_mock.mu);
    if (g_mock.ctx_rc != CUDA_SUCCESS) {
        // Deliberately write a non-null context to verify the hook checks return codes.
        *out = g_mock.ctx_error_output;
        return g_mock.ctx_rc;
    }
    *out = g_mock.ctx_value;
    return CUDA_SUCCESS;
}

CUresult mock_cuMemAlloc_v2(CUdeviceptr* ptr, size_t) {
    ++g_mock.alloc_calls;
    std::lock_guard<std::mutex> lock(g_mock.mu);
    if (g_mock.alloc_rc != CUDA_SUCCESS) return g_mock.alloc_rc;
    *ptr = g_mock.fixed_ptr_mode ? g_mock.fixed_ptr : (g_mock.next_ptr += 0x1000);
    return CUDA_SUCCESS;
}

CUresult mock_cuMemAllocManaged(CUdeviceptr* ptr, size_t bytes, unsigned) {
    return mock_cuMemAlloc_v2(ptr, bytes);
}

CUresult mock_cuMemAllocAsync(CUdeviceptr* ptr, size_t bytes, CUstream) {
    return mock_cuMemAlloc_v2(ptr, bytes);
}

CUresult mock_cuMemAllocAsync_ptsz(CUdeviceptr* ptr, size_t bytes, CUstream) {
    return mock_cuMemAlloc_v2(ptr, bytes);
}

CUresult mock_cuMemAllocFromPoolAsync(CUdeviceptr* ptr, size_t bytes, CUmemoryPool, CUstream) {
    return mock_cuMemAlloc_v2(ptr, bytes);
}

CUresult mock_cuMemAllocFromPoolAsync_ptsz(CUdeviceptr* ptr, size_t bytes, CUmemoryPool, CUstream) {
    return mock_cuMemAlloc_v2(ptr, bytes);
}

CUresult mock_cuMemFree_v2(CUdeviceptr) {
    ++g_mock.free_calls;
    std::lock_guard<std::mutex> lock(g_mock.mu);
    return g_mock.free_rc;
}

CUresult mock_cuMemFreeAsync(CUdeviceptr, CUstream) {
    ++g_mock.async_free_calls;
    std::lock_guard<std::mutex> lock(g_mock.mu);
    return g_mock.async_free_rc;
}

CUresult mock_cuMemFreeAsync_ptsz(CUdeviceptr, CUstream) {
    ++g_mock.async_free_calls;
    std::lock_guard<std::mutex> lock(g_mock.mu);
    return g_mock.async_free_rc;
}

CUresult mock_cuStreamSynchronize(CUstream) {
    ++g_mock.sync_calls;
    std::function<void()> cb;
    {
        std::lock_guard<std::mutex> lock(g_mock.mu);
        cb = g_mock.on_sync_enter;
    }
    if (cb) cb();
    std::lock_guard<std::mutex> lock(g_mock.mu);
    return g_mock.sync_rc;
}

CUresult mock_cuStreamSynchronize_ptsz(CUstream s) {
    return mock_cuStreamSynchronize(s);
}

CUresult mock_cuCtxSynchronize(void) {
    return mock_cuStreamSynchronize(nullptr);
}

CUresult mock_cuDeviceGetCount(int* count) {
    *count = 1;
    return CUDA_SUCCESS;
}

CUresult mock_cuCtxGetDevice(CUdevice* dev) {
    *dev = 0;
    return CUDA_SUCCESS;
}

CUresult mock_cuDeviceGetAttribute(int* value, CUdevice_attribute, CUdevice) {
    *value = 1;
    return CUDA_SUCCESS;
}

CUresult mock_cuMemGetInfo_v2(size_t* free_bytes, size_t* total_bytes) {
    *free_bytes = 1024;
    *total_bytes = 1024;
    return CUDA_SUCCESS;
}

void reset_hook_state() {
    std::lock_guard<std::timed_mutex> guard(local);
    pointers = {};
    handles = {};
    mappings = {};
    seq = 0;
    unknown_overlap_allocations = 0;
    pending_refund_allocations = 0;
    in_native = false;
    last_sample = 0;
    sampled_context = nullptr;
    sampled_confirmation = {};
    known_kernels.clear();
    pending_kernel_refresh = false;
    shared_backing = false;
}

struct Snapshot {
    size_t empty{};
    size_t active{};
    size_t pending_free{};
    size_t pending_refund{};
    size_t tracked_pending_refund_counter{};
    uint64_t last_seq{};
};

Snapshot take_snapshot() {
    std::lock_guard<std::timed_mutex> guard(local);
    Snapshot s{};
    for (const auto& r : pointers) {
        if (!r.bytes) {
            ++s.empty;
        } else if (r.state == RecordState::active) {
            ++s.active;
        } else if (r.state == RecordState::pending_free) {
            ++s.pending_free;
        } else if (r.state == RecordState::pending_refund) {
            ++s.pending_refund;
        }
    }
    s.tracked_pending_refund_counter = pending_refund_allocations;
    s.last_seq = seq;
    return s;
}

struct LedgerFixture {
    std::string path;

    explicit LedgerFixture(uint64_t limit = 1024 * 1024) {
        char tmpl[] = "/tmp/jetson-quota-test-XXXXXX";
        int fd = mkstemp(tmpl);
        assert(fd >= 0);
        path = tmpl;
        ReclaimableLedger l{};
        l.confirmed.usage.limit = limit;
        l.confirmed.usage.version = 3;
        ssize_t written = write(fd, &l, sizeof(l));
        assert(written == static_cast<ssize_t>(sizeof(l)));
        close(fd);
        setenv("JETSON_CUDA_QUOTA_FILE", path.c_str(), 1);
        reset_mock();
        reset_hook_state();
    }

    ~LedgerFixture() {
        unsetenv("JETSON_CUDA_QUOTA_FILE");
        unlink(path.c_str());
    }

    void reset_mock() {
        std::lock_guard<std::mutex> lock(g_mock.mu);
        g_mock.next_ptr = 0x100000;
        g_mock.fixed_ptr_mode = true;
        g_mock.fixed_ptr = 0x200000;
        g_mock.alloc_rc = CUDA_SUCCESS;
        g_mock.free_rc = CUDA_SUCCESS;
        g_mock.async_free_rc = CUDA_SUCCESS;
        g_mock.sync_rc = CUDA_SUCCESS;
        g_mock.ctx_rc = CUDA_SUCCESS;
        g_mock.ctx_value = kCtxA;
        g_mock.ctx_error_output = kCtxA;
        g_mock.alloc_calls = 0;
        g_mock.free_calls = 0;
        g_mock.async_free_calls = 0;
        g_mock.sync_calls = 0;
        g_mock.ctx_calls = 0;
        g_mock.on_sync_enter = nullptr;
        g_mock.update_hook = nullptr;
    }

    ReclaimableLedger read_ledger() const {
        int fd = open(path.c_str(), O_RDONLY);
        assert(fd >= 0);
        ReclaimableLedger l{};
        ssize_t n = read(fd, &l, sizeof(l));
        assert(n == static_cast<ssize_t>(sizeof(l)));
        close(fd);
        return l;
    }

    void write_ledger(const ReclaimableLedger& l) const {
        int fd = open(path.c_str(), O_RDWR);
        assert(fd >= 0);
        ssize_t n = write(fd, &l, sizeof(l));
        assert(n == static_cast<ssize_t>(sizeof(l)));
        close(fd);
    }

    ProcessUsage usage_for(uint64_t pid, uint64_t birth) const {
        auto l = read_ledger();
        for (const auto& p : l.confirmed.usage.processes) {
            if (p.pid == pid && p.birth == birth) return p;
        }
        return {};
    }

    ProcessUsage usage() const {
        return usage_for(uint64_t(getpid()), kTestBirthTime);
    }
};

void assert_clean_baseline(const LedgerFixture& f) {
    auto u = f.usage();
    auto s = take_snapshot();
    assert(u.committed == 0);
    assert(u.pending == 0);
    assert(u.managed == 0);
    assert(s.active == 0);
    assert(s.pending_free == 0);
    assert(s.pending_refund == 0);
    assert(s.tracked_pending_refund_counter == 0);
    assert(s.empty == 4096);
}

// --- Test Cases ---

// Must run before parent ever invokes current_context() so static lookup in child starts uninitialized.
void test_context_missing_entry_in_fresh_child() {
    pid_t pid = fork();
    assert(pid >= 0);
    if (pid == 0) {
        LedgerFixture f;
        g_mock.ctx_entry_missing = true;
        // Configure identical valid contexts in mock to prove missing symbol really blocks lookup.
        g_mock.ctx_rc = CUDA_SUCCESS;
        g_mock.ctx_value = kCtxA;

        CUdeviceptr p = 0;
        assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);
        assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
        assert(f.usage().committed == 64);

        assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
        assert(cuCtxSynchronize() == CUDA_SUCCESS);
        assert(g_mock.ctx_calls.load() == 0);
        assert(f.usage().committed == 64);
        assert(take_snapshot().pending_free == 1);
        assert(take_snapshot().pending_refund == 0);
        _exit(0);
    }
    int status = 0;
    assert(waitpid(pid, &status, 0) == pid);
    assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
}

void test_equal_size_async_reuse() {
    LedgerFixture f;
    CUdeviceptr p1 = 0, p2 = 0;
    assert(cuMemAllocAsync(&p1, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p1, kStream1) == CUDA_SUCCESS);
    assert(take_snapshot().last_seq == 1);
    assert(f.usage().committed == 64);

    assert(cuMemAllocAsync(&p2, 64, kStream1) == CUDA_SUCCESS);
    assert(p1 == p2);
    assert(f.usage().committed == 128);
    assert(cuMemFreeAsync(p2, kStream1) == CUDA_SUCCESS);
    assert(take_snapshot().last_seq == 2);
    assert(take_snapshot().pending_free == 2);
    assert(f.usage().pending == 0);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_unequal_size_async_reuse() {
    LedgerFixture f;
    CUdeviceptr p1 = 0, p2 = 0;
    assert(cuMemAllocAsync(&p1, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p1, kStream1) == CUDA_SUCCESS);
    assert(cuMemAllocAsync(&p2, 96, kStream1) == CUDA_SUCCESS);
    assert(p1 == p2);
    assert(cuMemFreeAsync(p2, kStream1) == CUDA_SUCCESS);
    assert(f.usage().committed == 160);
    assert(take_snapshot().pending_free == 2);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_mixed_async_then_sync_free_reuse() {
    LedgerFixture f;
    CUdeviceptr p1 = 0, p2 = 0;
    assert(cuMemAllocAsync(&p1, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p1, kStream1) == CUDA_SUCCESS);
    assert(cuMemAlloc_v2(&p2, 96) == CUDA_SUCCESS);
    assert(p1 == p2);
    assert(f.usage().committed == 160);

    assert(cuMemFree_v2(p2) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);
    assert(take_snapshot().active == 0);
    assert(take_snapshot().pending_free == 1);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_hundred_consecutive_reuses() {
    LedgerFixture f;
    CUdeviceptr p = 0;
    for (int i = 0; i < 100; ++i) {
        size_t bytes = (i == 0) ? 64 : 96;
        assert(cuMemAllocAsync(&p, bytes, kStream1) == CUDA_SUCCESS);
        assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
    }
    assert(f.usage().committed == 64 + 99 * 96);
    assert(take_snapshot().pending_free == 100);
    assert(take_snapshot().last_seq == 100);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_different_streams_isolation() {
    LedgerFixture f;
    CUdeviceptr p1 = 0, p2 = 0;
    assert(cuMemAllocAsync(&p1, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p1, kStream1) == CUDA_SUCCESS);
    assert(cuMemAllocAsync(&p2, 96, kStream2) == CUDA_SUCCESS);
    assert(p1 == p2);
    assert(cuMemFreeAsync(p2, kStream2) == CUDA_SUCCESS);
    assert(f.usage().committed == 160);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(f.usage().committed == 96);
    assert(take_snapshot().pending_free == 1);

    assert(cuStreamSynchronize(kStream2) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_per_thread_default_stream_isolation() {
    LedgerFixture f;
    CUdeviceptr p = 0;
    assert(cuMemAllocAsync_ptsz(&p, 64, nullptr) == CUDA_SUCCESS);
    assert(cuMemFreeAsync_ptsz(p, nullptr) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);

    // Legacy stream 0 sync on same thread must not match per-thread default stream.
    assert(cuStreamSynchronize(nullptr) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);

    // Per-thread default stream sync on a different thread must not match.
    std::thread other([&]() {
        assert(cuStreamSynchronize_ptsz(nullptr) == CUDA_SUCCESS);
        assert(cuStreamSynchronize(CU_STREAM_PER_THREAD) == CUDA_SUCCESS);
    });
    other.join();
    assert(f.usage().committed == 64);

    // Per-thread default stream sync on the submitting thread refunds.
    assert(cuStreamSynchronize_ptsz(nullptr) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_thread_id_reuse_does_not_refund_exited_thread() {
    LedgerFixture f;
    uint64_t creator_instance = 0;

    // Exited thread enqueues per-thread default stream free without synchronizing.
    std::thread creator([&]() {
        creator_instance = current_thread_instance();
        CUdeviceptr p = 0;
        assert(cuMemAllocAsync_ptsz(&p, 64, nullptr) == CUDA_SUCCESS);
        assert(cuMemFreeAsync_ptsz(p, nullptr) == CUDA_SUCCESS);
    });
    creator.join();
    assert(creator_instance != 0);
    assert(f.usage().committed == 64);
    assert(take_snapshot().pending_free == 1);

    // Spawn sequential short-lived threads (encouraging OS/glibc pthread_t reuse).
    // Each new thread must receive a strictly larger monotonic instance ID and
    // must NOT prematurely refund the exited thread's per-thread default stream.
    std::set<uint64_t> seen_ids{creator_instance};
    for (int i = 0; i < 32; ++i) {
        std::thread worker([&]() {
            const uint64_t id = current_thread_instance();
            assert(id > creator_instance);
            assert(seen_ids.insert(id).second);
            assert(cuStreamSynchronize_ptsz(nullptr) == CUDA_SUCCESS);
            assert(cuStreamSynchronize(CU_STREAM_PER_THREAD) == CUDA_SUCCESS);
        });
        worker.join();
        assert(f.usage().committed == 64);
        assert(take_snapshot().pending_free == 1);
    }

    // Context sync on the same Context covers all streams and safely refunds.
    assert(cuCtxSynchronize() == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_different_contexts_isolation() {
    LedgerFixture f;
    g_mock.ctx_value = kCtxA;
    CUdeviceptr p = 0;
    assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);

    g_mock.ctx_value = kCtxB;
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(cuCtxSynchronize() == CUDA_SUCCESS);
    assert(f.usage().committed == 64);
    assert(take_snapshot().pending_free == 1);

    g_mock.ctx_value = kCtxA;
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_concurrent_async_free_during_sync() {
    LedgerFixture f;
    CUdeviceptr p1 = 0, p2 = 0;
    assert(cuMemAllocAsync(&p1, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p1, kStream1) == CUDA_SUCCESS);
    assert(cuMemAllocAsync(&p2, 96, kStream1) == CUDA_SUCCESS);

    g_mock.on_sync_enter = [&]() {
        // Enqueue async free of p2 from another thread after sync captured `through`.
        std::thread concurrent_free([&]() {
            assert(cuMemFreeAsync(p2, kStream1) == CUDA_SUCCESS);
        });
        concurrent_free.join();
    };
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    g_mock.on_sync_enter = nullptr;

    assert(f.usage().committed == 96);
    assert(take_snapshot().pending_free == 1);

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_other_process_balance_preserved() {
    LedgerFixture f;
    auto l = f.read_ledger();
    l.confirmed.usage.processes[1].pid = 999999;
    l.confirmed.usage.processes[1].birth = 54321;
    l.confirmed.usage.processes[1].committed = 4096;
    l.confirmed.usage.processes[1].managed = 1024;
    f.write_ledger(l);

    CUdeviceptr p = 0;
    assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);

    auto peer = f.usage_for(999999, 54321);
    assert(peer.committed == 4096);
    assert(peer.managed == 1024);
}

void test_failure_injections_and_zero_unmatched_frees() {
    LedgerFixture f;
    CUdeviceptr p = 0;

    // Allocation failure rolls back reservation.
    g_mock.alloc_rc = CUDA_ERROR_OUT_OF_MEMORY;
    assert(cuMemAlloc_v2(&p, 64) == CUDA_ERROR_OUT_OF_MEMORY);
    assert_clean_baseline(f);
    g_mock.alloc_rc = CUDA_SUCCESS;

    assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);

    // Sync free failure preserves Active.
    g_mock.free_rc = CUDA_ERROR_INVALID_VALUE;
    assert(cuMemFree_v2(p) == CUDA_ERROR_INVALID_VALUE);
    assert(take_snapshot().active == 1);
    assert(f.usage().committed == 64);
    g_mock.free_rc = CUDA_SUCCESS;

    // Async free failure preserves Active.
    g_mock.async_free_rc = CUDA_ERROR_INVALID_VALUE;
    assert(cuMemFreeAsync(p, kStream1) == CUDA_ERROR_INVALID_VALUE);
    assert(take_snapshot().active == 1);
    assert(f.usage().committed == 64);
    g_mock.async_free_rc = CUDA_SUCCESS;

    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);

    // Zero address and unmatched frees preserve return codes and historical records.
    assert(cuMemFree_v2(0) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(0, kStream1) == CUDA_SUCCESS);
    assert(cuMemFree_v2(p) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
    assert(take_snapshot().pending_free == 1);
    assert(f.usage().committed == 64);

    // Sync failure preserves PendingFree.
    g_mock.sync_rc = CUDA_ERROR_UNKNOWN;
    assert(cuStreamSynchronize(kStream1) == CUDA_ERROR_UNKNOWN);
    assert(take_snapshot().pending_free == 1);
    assert(f.usage().committed == 64);
    g_mock.sync_rc = CUDA_SUCCESS;

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_sync_free_refund_failure_then_same_address_reuse() {
    LedgerFixture f;
    CUdeviceptr pA = 0, pB = 0;

    assert(cuMemAlloc_v2(&pA, 64) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);

    bool fail_64 = true;
    g_mock.update_hook = [&](size_t bytes, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change == kChangeRelease && bytes == 64 && fail_64) {
            *out = CUDA_ERROR_NOT_INITIALIZED;
            return true;
        }
        return false;
    };

    // Sync free succeeds in CUDA, ledger refund fails -> CUDA_SUCCESS, PendingRefund, still 64 B.
    assert(cuMemFree_v2(pA) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);
    {
        auto s = take_snapshot();
        assert(s.active == 0 && s.pending_free == 0 && s.pending_refund == 1);
        assert(s.tracked_pending_refund_counter == 1);
    }

    // Keep A's refund failing; B allocates 96 B at the same address P.
    assert(cuMemAllocAsync(&pB, 96, kStream1) == CUDA_SUCCESS);
    assert(pB == pA);
    assert(f.usage().committed == 160);
    {
        auto s = take_snapshot();
        assert(s.active == 1 && s.pending_refund == 1);
    }

    // Async free B updates only B's sequence; A remains PendingRefund.
    const uint64_t seq_before = take_snapshot().last_seq;
    assert(cuMemFreeAsync(pB, kStream1) == CUDA_SUCCESS);
    {
        auto s = take_snapshot();
        assert(s.active == 0 && s.pending_free == 1 && s.pending_refund == 1);
        assert(s.last_seq == seq_before + 1);
    }

    // Stream sync refunds B only; A's 64 B remains.
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);
    {
        auto s = take_snapshot();
        assert(s.active == 0 && s.pending_free == 0 && s.pending_refund == 1);
        assert(s.tracked_pending_refund_counter == 1);
    }

    // Recover ledger -> retry clears A without additional CUDA free calls.
    const int free_calls_before = g_mock.free_calls.load();
    fail_64 = false;
    assert(cuStreamSynchronize(kStream2) == CUDA_SUCCESS);
    assert_clean_baseline(f);
    assert(g_mock.free_calls.load() == free_calls_before);
}

void test_async_free_refund_failure_retry_on_subsequent_sync() {
    LedgerFixture f(1024);
    CUdeviceptr p = 0;
    assert(cuMemAllocManaged(&p, 64, 1) == CUDA_SUCCESS);
    assert(f.usage().committed == 64 && f.usage().managed == 64);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);

    bool fail_release = true;
    int release_attempts = 0;
    g_mock.update_hook = [&](size_t, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change == kChangeRelease) {
            ++release_attempts;
            if (fail_release) {
                *out = CUDA_ERROR_NOT_INITIALIZED;
                return true;
            }
        }
        return false;
    };

    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(release_attempts == 1);
    assert(f.usage().committed == 64 && f.usage().managed == 64);
    assert(take_snapshot().pending_refund == 1);
    assert(take_snapshot().pending_free == 0);

    // Continuous failure on subsequent sync on a different stream and even with unknown context.
    g_mock.ctx_rc = CUDA_ERROR_INVALID_CONTEXT;
    assert(cuStreamSynchronize(kStream2) == CUDA_SUCCESS);
    assert(release_attempts == 2);
    assert(f.usage().committed == 64 && f.usage().managed == 64);
    assert(take_snapshot().pending_refund == 1);

    // Recover -> subsequent sync on different stream refunds both committed and managed once.
    fail_release = false;
    const int async_free_calls_before = g_mock.async_free_calls.load();
    const int sync_calls_before = g_mock.sync_calls.load();
    assert(cuStreamSynchronize(kStream2) == CUDA_SUCCESS);
    assert(release_attempts == 3);
    assert_clean_baseline(f);
    assert(g_mock.async_free_calls.load() == async_free_calls_before);
    assert(g_mock.sync_calls.load() == sync_calls_before + 1);

    // Repeated syncs must not trigger additional ledger releases.
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(cuCtxSynchronize() == CUDA_SUCCESS);
    assert(release_attempts == 3);
    assert_clean_baseline(f);
}

void test_pending_refund_retry_before_quota_check() {
    LedgerFixture f(100);
    CUdeviceptr p = 0;
    assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);

    bool fail_release = true;
    g_mock.update_hook = [&](size_t, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change == kChangeRelease && fail_release) {
            *out = CUDA_ERROR_NOT_INITIALIZED;
            return true;
        }
        return false;
    };
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(take_snapshot().pending_refund == 1);
    assert(f.usage().committed == 64);

    // While retry fails, PendingRefund bytes still count against quota -> OOM without native alloc.
    const int alloc_before = g_mock.alloc_calls.load();
    CUdeviceptr p2 = 0;
    assert(cuMemAlloc_v2(&p2, 96) == CUDA_ERROR_OUT_OF_MEMORY);
    assert(g_mock.alloc_calls.load() == alloc_before);
    assert(take_snapshot().pending_refund == 1);

    // Once ledger recovers, next pointer allocation retries before quota check and succeeds.
    const int free_before = g_mock.free_calls.load();
    const int sync_before = g_mock.sync_calls.load();
    fail_release = false;
    assert(cuMemAlloc_v2(&p2, 96) == CUDA_SUCCESS);
    assert(f.usage().committed == 96);
    assert(take_snapshot().pending_refund == 0);
    assert(take_snapshot().active == 1);
    assert(g_mock.free_calls.load() == free_before);
    assert(g_mock.sync_calls.load() == sync_before);

    assert(cuMemFree_v2(p2) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_pending_refund_retry_before_empty_slot_check() {
    LedgerFixture f(1024 * 1024);
    g_mock.fixed_ptr_mode = false;
    bool fail_release = true;
    g_mock.update_hook = [&](size_t, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change == kChangeRelease && fail_release) {
            *out = CUDA_ERROR_NOT_INITIALIZED;
            return true;
        }
        return false;
    };

    CUdeviceptr p0 = 0;
    assert(cuMemAlloc_v2(&p0, 64) == CUDA_SUCCESS);
    assert(cuMemFree_v2(p0) == CUDA_SUCCESS);
    std::vector<CUdeviceptr> active_ptrs;
    active_ptrs.reserve(4095);
    for (int i = 1; i < 4096; ++i) {
        CUdeviceptr p = 0;
        assert(cuMemAlloc_v2(&p, 16) == CUDA_SUCCESS);
        active_ptrs.push_back(p);
    }
    assert(take_snapshot().empty == 0);
    assert(take_snapshot().pending_refund == 1);
    assert(take_snapshot().active == 4095);

    const int alloc_before = g_mock.alloc_calls.load();
    CUdeviceptr extra = 0;
    assert(cuMemAlloc_v2(&extra, 32) == CUDA_ERROR_OUT_OF_MEMORY);
    assert(g_mock.alloc_calls.load() == alloc_before);

    // Recover -> next pointer allocation reclaims slot 0 before empty-slot check.
    fail_release = false;
    assert(cuMemAlloc_v2(&extra, 32) == CUDA_SUCCESS);
    assert(take_snapshot().pending_refund == 0);
    assert(take_snapshot().active == 4096);

    assert(cuMemFree_v2(extra) == CUDA_SUCCESS);
    for (auto p : active_ptrs) assert(cuMemFree_v2(p) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_pending_refund_concurrent_retries_refund_once() {
    LedgerFixture f(1024 * 1024);
    g_mock.fixed_ptr_mode = false;
    std::atomic<bool> fail_release{true};
    std::atomic<int> real_release_entries{0};

    g_mock.update_hook = [&](size_t, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change != kChangeRelease) return false;
        if (fail_release.load()) {
            *out = CUDA_ERROR_NOT_INITIALIZED;
            return true;
        }
        if (real_release_entries.fetch_add(1) == 0) {
            // Brief delay on the first release so racing threads contend on `local`.
            std::this_thread::sleep_for(std::chrono::milliseconds(5));
        }
        return false;
    };

    for (int i = 0; i < 16; ++i) {
        CUdeviceptr p = 0;
        assert(cuMemAllocManaged(&p, 64, 1) == CUDA_SUCCESS);
        assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
    }
    assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
    assert(take_snapshot().pending_refund == 16);
    assert(f.usage().committed == 16 * 64 && f.usage().managed == 16 * 64);

    fail_release.store(false);
    std::vector<std::thread> threads;
    std::vector<CUdeviceptr> new_ptrs(4, 0);
    for (int t = 0; t < 4; ++t) {
        threads.emplace_back([&, t]() {
            if (t % 2 == 0) {
                assert(cuStreamSynchronize(kStream2) == CUDA_SUCCESS);
            } else {
                assert(cuMemAlloc_v2(&new_ptrs[t], 32) == CUDA_SUCCESS);
            }
        });
    }
    for (auto& th : threads) th.join();

    assert(real_release_entries.load() == 16);
    assert(take_snapshot().pending_refund == 0);
    assert(f.usage().managed == 0);
    assert(f.usage().committed == 2 * 32);

    for (auto p : new_ptrs) if (p) assert(cuMemFree_v2(p) == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void test_pending_refund_retry_obeys_registration_budget() {
    LedgerFixture f(1024);
    CUdeviceptr p = 0;
    assert(cuMemAlloc_v2(&p, 64) == CUDA_SUCCESS);

    bool fail_release = true;
    g_mock.update_hook = [&](size_t, bool, int change, const AdmissionDeadline*, CUresult* out) {
        if (change == kChangeRelease && fail_release) {
            *out = CUDA_ERROR_NOT_INITIALIZED;
            return true;
        }
        return false;
    };
    assert(cuMemFree_v2(p) == CUDA_SUCCESS);
    assert(take_snapshot().pending_refund == 1);
    g_mock.update_hook = nullptr;

    // Hold an exclusive flock on the real ledger file so retry hits the 2s registration budget.
    int lock_fd = open(f.path.c_str(), O_RDWR);
    assert(lock_fd >= 0);
    assert(flock(lock_fd, LOCK_EX) == 0);

    const int alloc_before = g_mock.alloc_calls.load();
    const auto t0 = AdmissionClock::now();
    CUdeviceptr p2 = 0;
    const CUresult rc = cuMemAlloc_v2(&p2, 64);
    const auto elapsed_ms = std::chrono::duration_cast<std::chrono::milliseconds>(
                                AdmissionClock::now() - t0)
                                .count();

    flock(lock_fd, LOCK_UN);
    close(lock_fd);

    assert(rc == CUDA_ERROR_NOT_INITIALIZED);
    assert(g_mock.alloc_calls.load() == alloc_before);
    assert(elapsed_ms >= 1800 && elapsed_ms < 4000);
    assert(take_snapshot().pending_refund == 1);

    assert(cuCtxSynchronize() == CUDA_SUCCESS);
    assert_clean_baseline(f);
}

void run_context_unknown_case(CUresult alloc_rc, CUcontext alloc_ctx,
                              CUresult sync_rc, CUcontext sync_ctx) {
    LedgerFixture f;
    g_mock.ctx_rc = alloc_rc;
    g_mock.ctx_value = alloc_ctx;
    // On error, mock writes kCtxA so we also catch any code that ignores return codes.
    g_mock.ctx_error_output = kCtxA;

    CUdeviceptr p = 0;
    assert(cuMemAllocAsync(&p, 64, kStream1) == CUDA_SUCCESS);
    assert(cuMemFreeAsync(p, kStream1) == CUDA_SUCCESS);
    assert(f.usage().committed == 64);

    // Context B sync under the specified sync-side query behavior must not refund A.
    g_mock.ctx_rc = sync_rc;
    g_mock.ctx_value = sync_ctx;
    assert(cuCtxSynchronize() == CUDA_SUCCESS);
    assert(f.usage().committed == 64);
    assert(take_snapshot().pending_free == 1);
    assert(take_snapshot().pending_refund == 0);

    const bool alloc_valid = (alloc_rc == CUDA_SUCCESS && alloc_ctx != nullptr);
    if (alloc_valid) {
        // Sync-side failure on A cannot confirm; subsequent valid sync on A refunds.
        assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
        assert(f.usage().committed == 64);
        assert(take_snapshot().pending_free == 1);

        g_mock.ctx_rc = CUDA_SUCCESS;
        g_mock.ctx_value = kCtxA;
        assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
        assert_clean_baseline(f);
    } else {
        // Alloc-side unknown: valid A sync and even same-address reuse with valid A cannot clear A.
        g_mock.ctx_rc = CUDA_SUCCESS;
        g_mock.ctx_value = kCtxA;
        assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
        assert(cuCtxSynchronize() == CUDA_SUCCESS);
        assert(f.usage().committed == 64);
        assert(take_snapshot().pending_free == 1);

        CUdeviceptr pB = 0;
        assert(cuMemAllocAsync(&pB, 96, kStream1) == CUDA_SUCCESS);
        assert(pB == p);
        assert(cuMemFreeAsync(pB, kStream1) == CUDA_SUCCESS);
        assert(f.usage().committed == 160);
        assert(cuStreamSynchronize(kStream1) == CUDA_SUCCESS);
        assert(f.usage().committed == 64);
        assert(take_snapshot().pending_free == 1);
    }
}

void test_context_unknown_matrix() {
    // Alloc-side failure + Sync-side valid (both CTX_B and CTX_A)
    run_context_unknown_case(CUDA_ERROR_INVALID_CONTEXT, kCtxA, CUDA_SUCCESS, kCtxB);
    run_context_unknown_case(CUDA_ERROR_INVALID_CONTEXT, kCtxA, CUDA_SUCCESS, kCtxA);
    run_context_unknown_case(CUDA_SUCCESS, nullptr, CUDA_SUCCESS, kCtxB);
    run_context_unknown_case(CUDA_SUCCESS, nullptr, CUDA_SUCCESS, kCtxA);

    // Sync-side failure + Alloc-side valid CTX_A
    run_context_unknown_case(CUDA_SUCCESS, kCtxA, CUDA_ERROR_INVALID_CONTEXT, kCtxB);
    run_context_unknown_case(CUDA_SUCCESS, kCtxA, CUDA_SUCCESS, nullptr);

    // Both-side failures (two unknowns must never match)
    run_context_unknown_case(CUDA_ERROR_INVALID_CONTEXT, kCtxA, CUDA_ERROR_INVALID_CONTEXT, kCtxB);
    run_context_unknown_case(CUDA_SUCCESS, nullptr, CUDA_SUCCESS, nullptr);
    run_context_unknown_case(CUDA_ERROR_INVALID_CONTEXT, kCtxA, CUDA_SUCCESS, nullptr);
    run_context_unknown_case(CUDA_SUCCESS, nullptr, CUDA_ERROR_INVALID_CONTEXT, kCtxB);
}

} // namespace

void* jetson_quota_test_driver_symbol(const char* name) {
    if (!std::strcmp(name, "cuCtxGetCurrent")) {
        return g_mock.ctx_entry_missing ? nullptr : reinterpret_cast<void*>(&mock_cuCtxGetCurrent);
    }
    if (!std::strcmp(name, "cuMemAlloc_v2")) return reinterpret_cast<void*>(&mock_cuMemAlloc_v2);
    if (!std::strcmp(name, "cuMemAllocManaged")) return reinterpret_cast<void*>(&mock_cuMemAllocManaged);
    if (!std::strcmp(name, "cuMemAllocAsync")) return reinterpret_cast<void*>(&mock_cuMemAllocAsync);
    if (!std::strcmp(name, "cuMemAllocAsync_ptsz")) return reinterpret_cast<void*>(&mock_cuMemAllocAsync_ptsz);
    if (!std::strcmp(name, "cuMemAllocFromPoolAsync")) return reinterpret_cast<void*>(&mock_cuMemAllocFromPoolAsync);
    if (!std::strcmp(name, "cuMemAllocFromPoolAsync_ptsz")) return reinterpret_cast<void*>(&mock_cuMemAllocFromPoolAsync_ptsz);
    if (!std::strcmp(name, "cuMemFree_v2")) return reinterpret_cast<void*>(&mock_cuMemFree_v2);
    if (!std::strcmp(name, "cuMemFreeAsync")) return reinterpret_cast<void*>(&mock_cuMemFreeAsync);
    if (!std::strcmp(name, "cuMemFreeAsync_ptsz")) return reinterpret_cast<void*>(&mock_cuMemFreeAsync_ptsz);
    if (!std::strcmp(name, "cuStreamSynchronize")) return reinterpret_cast<void*>(&mock_cuStreamSynchronize);
    if (!std::strcmp(name, "cuStreamSynchronize_ptsz")) return reinterpret_cast<void*>(&mock_cuStreamSynchronize_ptsz);
    if (!std::strcmp(name, "cuCtxSynchronize")) return reinterpret_cast<void*>(&mock_cuCtxSynchronize);
    if (!std::strcmp(name, "cuDeviceGetCount")) return reinterpret_cast<void*>(&mock_cuDeviceGetCount);
    if (!std::strcmp(name, "cuCtxGetDevice")) return reinterpret_cast<void*>(&mock_cuCtxGetDevice);
    if (!std::strcmp(name, "cuDeviceGetAttribute")) return reinterpret_cast<void*>(&mock_cuDeviceGetAttribute);
    if (!std::strcmp(name, "cuMemGetInfo_v2")) return reinterpret_cast<void*>(&mock_cuMemGetInfo_v2);
    return nullptr;
}

uint64_t jetson_quota_test_birth_time() {
    return kTestBirthTime;
}

bool jetson_quota_test_intercept_update(size_t bytes, bool managed, int change,
                                        const std::chrono::steady_clock::time_point* deadline,
                                        CUresult* out) {
    if (g_mock.update_hook) return g_mock.update_hook(bytes, managed, change, deadline, out);
    return false;
}

int main() {
    struct Case {
        const char* name;
        void (*fn)();
    };
    const Case cases[] = {
        {"context_missing_entry_in_fresh_child", test_context_missing_entry_in_fresh_child},
        {"equal_size_async_reuse", test_equal_size_async_reuse},
        {"unequal_size_async_reuse", test_unequal_size_async_reuse},
        {"mixed_async_then_sync_free_reuse", test_mixed_async_then_sync_free_reuse},
        {"hundred_consecutive_reuses", test_hundred_consecutive_reuses},
        {"different_streams_isolation", test_different_streams_isolation},
        {"per_thread_default_stream_isolation", test_per_thread_default_stream_isolation},
        {"thread_id_reuse_does_not_refund_exited_thread", test_thread_id_reuse_does_not_refund_exited_thread},
        {"different_contexts_isolation", test_different_contexts_isolation},
        {"concurrent_async_free_during_sync", test_concurrent_async_free_during_sync},
        {"other_process_balance_preserved", test_other_process_balance_preserved},
        {"failure_injections_and_zero_unmatched_frees", test_failure_injections_and_zero_unmatched_frees},
        {"sync_free_refund_failure_then_same_address_reuse", test_sync_free_refund_failure_then_same_address_reuse},
        {"async_free_refund_failure_retry_on_subsequent_sync", test_async_free_refund_failure_retry_on_subsequent_sync},
        {"pending_refund_retry_before_quota_check", test_pending_refund_retry_before_quota_check},
        {"pending_refund_retry_before_empty_slot_check", test_pending_refund_retry_before_empty_slot_check},
        {"pending_refund_concurrent_retries_refund_once", test_pending_refund_concurrent_retries_refund_once},
        {"pending_refund_retry_obeys_registration_budget", test_pending_refund_retry_obeys_registration_budget},
        {"context_unknown_matrix", test_context_unknown_matrix},
    };
    for (const auto& c : cases) {
        std::cout << "[RUN ] " << c.name << std::endl;
        c.fn();
        std::cout << "[PASS] " << c.name << std::endl;
    }
    std::cout << "Passed " << (sizeof(cases) / sizeof(cases[0])) << " hook regression cases." << std::endl;
    return 0;
}
