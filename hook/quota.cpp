#include <cuda.h>
#include "ledger.hpp"
#include <algorithm>
#include <array>
#include <atomic>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <limits>
#include <pthread.h>
#include <chrono>
#include <thread>
#include <time.h>
#include <unordered_set>
#include <dlfcn.h>
#include <fcntl.h>
#include <fstream>
#include <mutex>
#include <sstream>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#undef cuGetProcAddress
#ifdef JETSON_QUOTA_HOOK_TESTING
#ifndef CLOCK_BOOTTIME
#define CLOCK_BOOTTIME CLOCK_MONOTONIC
#endif
void* jetson_quota_test_driver_symbol(const char* name);
uint64_t jetson_quota_test_birth_time();
bool jetson_quota_test_intercept_update(size_t bytes, bool managed, int change,
                                        const std::chrono::steady_clock::time_point* deadline,
                                        CUresult* out);
#endif
extern "C" CUresult CUDAAPI cuGetProcAddress(const char*, void**, int, cuuint64_t);
extern "C" CUresult CUDAAPI cuMemAllocAsync_ptsz(CUdeviceptr*, size_t, CUstream);
extern "C" CUresult CUDAAPI cuMemAllocFromPoolAsync_ptsz(CUdeviceptr*, size_t, CUmemoryPool, CUstream);
extern "C" CUresult CUDAAPI cuMemFreeAsync_ptsz(CUdeviceptr, CUstream);
extern "C" CUresult CUDAAPI cuStreamSynchronize_ptsz(CUstream);

namespace {
#ifndef JETSON_QUOTA_HOOK_TESTING
using Lookup = void* (*)(void*, const char*);

Lookup libc_lookup() {
    static auto lookup = reinterpret_cast<Lookup>(dlvsym(RTLD_NEXT, "dlsym", "GLIBC_2.17"));
    return lookup;
}
#endif

template<class Function>
Function driver_symbol(const char* name) {
#ifdef JETSON_QUOTA_HOOK_TESTING
    return reinterpret_cast<Function>(jetson_quota_test_driver_symbol(name));
#else
    static void* driver = dlopen("libcuda.so.1", RTLD_NOW | RTLD_LOCAL);
    auto lookup = libc_lookup();
    return driver && lookup ? reinterpret_cast<Function>(lookup(driver, name)) : nullptr;
#endif
}

uint64_t birth_time() {
#ifdef JETSON_QUOTA_HOOK_TESTING
    return jetson_quota_test_birth_time();
#else
    std::ifstream file("/proc/self/stat");
    std::string line;
    if (!std::getline(file, line)) return 0;
    auto where = line.rfind(") ");
    if (where == std::string::npos) return 0;
    std::istringstream fields(line.substr(where + 2));
    std::string ignored;
    for (int field = 3; field < 22; ++field) fields >> ignored;
    uint64_t birth = 0;
    fields >> birth;
    return birth;
#endif
}

uint64_t monotonic() {
    timespec now{};
    if (clock_gettime(CLOCK_MONOTONIC, &now)) return 0;
    return uint64_t(now.tv_sec) * 1000000000 + uint64_t(now.tv_nsec);
}

const char* ledger_path() {
    return std::getenv("JETSON_CUDA_QUOTA_FILE");
}

void notify_node() {
    const char* path = ledger_path();
    if (!path || !*path) return;
    int fd = open(path, O_WRONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) return;
    // Updating both timestamps produces IN_ATTRIB. Ledger writes instead
    // produce IN_MODIFY, which the node ignores to avoid waking itself.
    const timespec timestamps[2]{{0, UTIME_NOW}, {0, UTIME_NOW}};
    futimens(fd, timestamps);
    close(fd);
}

std::atomic<pid_t> notify_pid{};

void notify_on_exit() {
    if (getpid() == notify_pid.load(std::memory_order_relaxed)) notify_node();
}

void register_exit_notification(pid_t pid) {
    // On fork the child inherits the callback. Only a child that registers a
    // slot changes notify_pid to its own PID.
    static const bool registered = std::atexit(notify_on_exit) == 0;
    if (registered) notify_pid.store(pid, std::memory_order_relaxed);
}

using AdmissionClock = std::chrono::steady_clock;
using AdmissionDeadline = AdmissionClock::time_point;
constexpr auto registration_budget = std::chrono::seconds(2);
constexpr auto lock_retry_interval = std::chrono::milliseconds(10);

void wait_for_ledger(AdmissionDeadline deadline) {
    std::this_thread::sleep_until(std::min(deadline, AdmissionClock::now() + lock_retry_interval));
}

class SharedLedger {
public:
    explicit SharedLedger(const AdmissionDeadline* deadline = nullptr) {
        const char* path = ledger_path();
        if (!path || !*path) return;
        fd = open(path, O_RDWR | O_CLOEXEC | O_NOFOLLOW);
        if (fd < 0) return;
        if (!lock(deadline)) return;
        struct stat info{};
        if (fstat(fd, &info) || !S_ISREG(info.st_mode) ||
            (info.st_size != sizeof(Ledger) && info.st_size != sizeof(ConfirmedLedger) &&
             info.st_size != sizeof(ReclaimableLedger))) return;
        mapped_size = info.st_size;
        void* mapping = mmap(nullptr, mapped_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
        if (mapping == MAP_FAILED) return;
        data = static_cast<Ledger*>(mapping);
        uint64_t version = 1;
        if (mapped_size == sizeof(ConfirmedLedger)) version = 2;
        if (mapped_size == sizeof(ReclaimableLedger)) version = 3;
        if (data->version != version || !data->limit) {
            munmap(data, mapped_size);
            data = nullptr;
        }
    }
    ~SharedLedger() {
        if (data) munmap(data, mapped_size);
        if (fd >= 0) close(fd);
    }
    SharedLedger(const SharedLedger&) = delete;
    SharedLedger& operator=(const SharedLedger&) = delete;

    Ledger* data{};

    ConfirmedLedger* confirmations() const {
        if (data && mapped_size >= sizeof(ConfirmedLedger))
            return reinterpret_cast<ConfirmedLedger*>(data);
        return nullptr;
    }

    uint8_t* reap_flag(const ProcessUsage& owner) const {
        if (!data || mapped_size != sizeof(ReclaimableLedger)) return nullptr;
        auto* state = reinterpret_cast<ReclaimableLedger*>(data);
        return &state->reap_safe[&owner - data->processes];
    }

private:
    bool lock(const AdmissionDeadline* deadline) const {
        while (!deadline || AdmissionClock::now() < *deadline) {
            if (flock(fd, LOCK_EX | (deadline ? LOCK_NB : 0)) == 0)
                return !deadline || AdmissionClock::now() < *deadline;
            if (errno == EINTR) continue;
            if (!deadline || errno != EWOULDBLOCK) return false;
            wait_for_ledger(*deadline);
        }
        return false;
    }

    size_t mapped_size{};
    int fd{-1};
};

ProcessUsage* process(Ledger& ledger, uint64_t pid, uint64_t birth) {
    for (auto& slot : ledger.processes)
        if (slot.pid == pid && slot.birth == birth) return &slot;
    return nullptr;
}

#ifndef JETSON_QUOTA_HOOK_TESTING
void* heartbeat(void*) {
    const auto pid = uint64_t(getpid());
    const auto birth = birth_time();
    while (true) {
        {
            SharedLedger shared;
            auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
            if (owner) owner->heartbeat = monotonic();
        }
        timespec interval{60, 0};
        while (nanosleep(&interval, &interval) && errno == EINTR) {}
    }
}
#endif

enum class Change { reserve, commit, rollback, release, backing };
enum class Backing { unchanged, attempt, preserved, rejected };
enum class AllocationPath { ordinary, managed, known_overlap, unknown_overlap, pool };

constexpr uint64_t confirmation_lifetime = 35ULL * 1000000000;

uint64_t confirmation_time() {
    timespec now{};
    if (clock_gettime(CLOCK_BOOTTIME, &now)) return 0;
    return uint64_t(now.tv_sec) * 1000000000 + uint64_t(now.tv_nsec);
}

struct ClockDomain {
    std::array<uint8_t, 16> boot{};
    uint64_t time_namespace{};
};

ClockDomain read_clock_domain() {
    std::ifstream file("/proc/sys/kernel/random/boot_id");
    std::string uuid;
    if (!(file >> uuid)) return {};
    ClockDomain domain{};
    size_t digits = 0;
    for (char c : uuid) {
        if (c == '-') continue;
        if (digits >= 32) return {};
        constexpr char hex[] = "0123456789abcdef";
        auto digit = std::strchr(hex, c);
        if (!digit) return {};
        domain.boot[digits / 2] = (domain.boot[digits / 2] << 4) | (digit - hex);
        ++digits;
    }
    struct stat info{};
    if (digits != 32 || stat("/proc/self/ns/time", &info)) return {};
    domain.time_namespace = info.st_ino;
    return domain;
}

const ClockDomain& clock_domain() {
    static thread_local pid_t pid{};
    static thread_local ClockDomain domain{};
    const auto current = getpid();
    if (pid != current) {
        domain = read_clock_domain();
        pid = current;
    }
    return domain;
}

uint64_t confirmation_valid(const SharedLedger& shared, const ProcessUsage& owner, uint64_t now,
                            const ClockDomain& domain) {
    auto* state = shared.confirmations();
    if (!state || !owner.mps_host_pid || (owner.mps_host_pid >> 63) ||
        !domain.time_namespace || domain.time_namespace != state->time_namespace ||
        std::memcmp(domain.boot.data(), state->boot_id, domain.boot.size())) return 0;
    auto observed = state->observations[&owner - shared.data->processes];
    if (!observed || now < observed || now - observed >= confirmation_lifetime) return 0;
    return observed;
}

struct MPSConfirmation {
    uint64_t observed{};
    uint64_t host_pid{};
};

bool client_override_seen = std::getenv("CUDA_MPS_PINNED_DEVICE_MEM_LIMIT") != nullptr;

bool client_limit_overridden() {
    // Removing the variable alone cannot establish the effective limit of
    // an existing CUDA client.
    client_override_seen = client_override_seen || std::getenv("CUDA_MPS_PINNED_DEVICE_MEM_LIMIT");
    return client_override_seen;
}

CUresult update(size_t bytes, bool managed, Change change, MPSConfirmation confirmation = {},
                bool invalidate_sample = false, Backing backing = Backing::unchanged,
                const AdmissionDeadline* deadline = nullptr, bool* full = nullptr) {
    if (full) *full = false;
#ifdef JETSON_QUOTA_HOOK_TESTING
    CUresult injected = CUDA_SUCCESS;
    if (jetson_quota_test_intercept_update(bytes, managed, static_cast<int>(change), deadline, &injected))
        return injected;
#endif
    SharedLedger shared(deadline);
    if (!shared.data || (deadline && AdmissionClock::now() >= *deadline)) return CUDA_ERROR_NOT_INITIALIZED;
    const bool tracks_backing = shared.reap_flag(shared.data->processes[0]) != nullptr;
    const bool begins_backing = backing == Backing::attempt;
    const bool may_register = change == Change::reserve || (change == Change::backing && begins_backing);
    if (change == Change::backing && !tracks_backing && begins_backing) return CUDA_SUCCESS;
    auto& ledger = *shared.data;
    const auto pid = uint64_t(getpid());
    const auto birth = birth_time();
    if (!birth || (deadline && AdmissionClock::now() >= *deadline)) return CUDA_ERROR_NOT_INITIALIZED;
    auto* owner = process(ledger, pid, birth);
    if (!owner && may_register) {
        for (auto& slot : ledger.processes) {
            if (slot.pid) continue;
            slot = {};
            if (auto* state = shared.confirmations())
                state->observations[&slot - ledger.processes] = 0;
            slot.pid = pid;
            slot.birth = birth;
            slot.heartbeat = monotonic();
            if (auto* flag = shared.reap_flag(slot)) *flag = 0;
#ifndef JETSON_QUOTA_HOOK_TESTING
            pthread_t thread;
            if (pthread_create(&thread, nullptr, heartbeat, nullptr)) {
                slot = {};
                return CUDA_ERROR_NOT_INITIALIZED;
            }
            pthread_detach(thread);
#endif
            if (auto* flag = shared.reap_flag(slot)) {
                *flag = slot_reap_safe;
                register_exit_notification(pid);
            }
            owner = &slot;
            break;
        }
    }
    if (!owner) {
        if (change == Change::backing && !tracks_backing) return CUDA_SUCCESS;
        if (full) *full = may_register && tracks_backing;
        return CUDA_ERROR_NOT_INITIALIZED;
    }
    switch (change) {
    case Change::reserve: {
        unsigned owners = 0;
        __uint128_t used = 0;
        const auto now = confirmation_time();
        const auto domain = clock_domain();
        const bool overridden = client_limit_overridden();
        if (overridden) owner->calibration = 0;
        bool confirmed = false;
        for (auto& slot : ledger.processes) {
            if (!slot.pid) continue;
            ++owners;
            auto valid = confirmation_valid(shared, slot, now, domain);
            if (&slot == owner)
                confirmed = !overridden && valid && confirmation.observed == valid &&
                            confirmation.host_pid == slot.mps_host_pid;
            used += __uint128_t(slot.committed) + slot.pending + (valid ? slot.calibration : 0);
        }
        bool enforce = owners > 1 || managed || owner->managed || !confirmed;
        if ((enforce && used + bytes > ledger.limit) ||
            __uint128_t(owner->committed) + owner->pending + bytes > std::numeric_limits<uint64_t>::max()) {
            return CUDA_ERROR_OUT_OF_MEMORY;
        }
        owner->pending += bytes;
        if (managed) owner->managed += bytes;
        break;
    }
    case Change::commit:
        if (owner->pending < bytes) return CUDA_ERROR_UNKNOWN;
        owner->pending -= bytes;
        owner->committed += bytes;
        if (invalidate_sample) owner->calibration = 0;
        break;
    case Change::rollback:
        if (owner->pending < bytes || (managed && owner->managed < bytes)) return CUDA_ERROR_UNKNOWN;
        owner->pending -= bytes;
        if (managed) owner->managed -= bytes;
        break;
    case Change::release:
        if (owner->committed < bytes || (managed && owner->managed < bytes)) return CUDA_ERROR_UNKNOWN;
        owner->committed -= bytes;
        if (managed) owner->managed -= bytes;
        break;
    case Change::backing:
        if (backing == Backing::preserved) owner->calibration = 0;
        break;
    }
    if (auto* flag = shared.reap_flag(*owner)) {
        switch (backing) {
        case Backing::attempt:
            // Backing operations are serialized within the process. An
            // existing pending bit therefore belongs to an unsettled call.
            if (*flag & slot_backing_pending) *flag &= ~slot_reap_safe;
            *flag |= slot_backing_pending;
            break;
        case Backing::rejected:
            *flag &= ~slot_backing_pending;
            break;
        case Backing::preserved:
            *flag &= ~(slot_backing_pending | slot_reap_safe);
            break;
        case Backing::unchanged:
            break;
        }
    }
    return CUDA_SUCCESS;
}

CUresult admit(size_t bytes, bool managed, Change change, MPSConfirmation confirmation,
               Backing backing, AdmissionDeadline deadline) {
    auto next_signal = AdmissionClock::now();
    while (AdmissionClock::now() < deadline) {
        bool full = false;
        auto result = update(bytes, managed, change, confirmation, false, backing, &deadline, &full);
        if (!full) return result;
        const auto now = AdmissionClock::now();
        if (now >= deadline) break;
        if (now >= next_signal) {
            notify_node();
            next_signal = now + std::chrono::milliseconds(100);
        }
        // The update has released the file lock, allowing node reconciliation.
        wait_for_ledger(deadline);
    }
    return CUDA_ERROR_NOT_INITIALIZED;
}

Backing failed_backing(CUresult result) {
    switch (result) {
    case CUDA_ERROR_INVALID_VALUE:
    case CUDA_ERROR_INVALID_HANDLE:
    case CUDA_ERROR_INVALID_CONTEXT:
    case CUDA_ERROR_NOT_INITIALIZED:
    case CUDA_ERROR_NOT_SUPPORTED:
        return Backing::rejected;
    default:
        return Backing::preserved;
    }
}

enum class RecordState : uint8_t {
    empty,
    active,
    pending_free,
    pending_refund,
};

struct Record {
    uint64_t key{};
    size_t bytes{};
    CUstream pending_stream{};
    uint64_t sequence{};
    unsigned maps{};
    bool released{};
    bool managed{};
    bool unknown_overlap{};
    RecordState state{};
    CUcontext context{};
    uint64_t pending_thread{};
    bool per_thread{};
};
struct Mapping {
    CUdeviceptr address{};
    size_t bytes{};
    CUmemGenericAllocationHandle handle{};
};
std::timed_mutex local;
std::array<Record, 4096> pointers{};
std::array<Record, 4096> handles{};
std::array<Mapping, 4096> mappings{};
uint64_t seq = 0;
std::atomic<uint64_t> next_thread_instance{0};
size_t unknown_overlap_allocations = 0;
size_t pending_refund_allocations = 0;
thread_local bool in_native = false;
uint64_t last_sample = 0;
CUcontext sampled_context = nullptr;
MPSConfirmation sampled_confirmation{};
std::unordered_set<CUfunction> known_kernels;
bool pending_kernel_refresh = false;
bool shared_backing = false;

uint64_t current_thread_instance() {
    thread_local const uint64_t id = next_thread_instance.fetch_add(1, std::memory_order_relaxed) + 1;
    return id;
}

CUcontext current_context() {
    static auto current = driver_symbol<decltype(&cuCtxGetCurrent)>("cuCtxGetCurrent");
    CUcontext context{};
    if (!current || current(&context) != CUDA_SUCCESS || !context) return nullptr;
    return context;
}

bool same_valid_context(CUcontext allocation_context, CUcontext synchronized_context) {
    return allocation_context && synchronized_context && allocation_context == synchronized_context;
}

bool current_integrated_device() {
    static auto count = driver_symbol<decltype(&cuDeviceGetCount)>("cuDeviceGetCount");
    static auto current = driver_symbol<decltype(&cuCtxGetDevice)>("cuCtxGetDevice");
    static auto attribute = driver_symbol<decltype(&cuDeviceGetAttribute)>("cuDeviceGetAttribute");
    int devices{}, integrated{};
    CUdevice device{};
    return count && current && attribute && count(&devices) == CUDA_SUCCESS && devices == 1 &&
           current(&device) == CUDA_SUCCESS && device == 0 &&
           attribute(&integrated, CU_DEVICE_ATTRIBUTE_INTEGRATED, device) == CUDA_SUCCESS && integrated == 1;
}

void clear_calibration(uint64_t pid, uint64_t birth, const AdmissionDeadline* deadline) {
    sampled_confirmation = {};
    SharedLedger shared(deadline);
    auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
    if (owner) owner->calibration = 0;
}

MPSConfirmation sample(bool force = false, const AdmissionDeadline* deadline = nullptr) {
    const auto pid = uint64_t(getpid());
    const auto birth = birth_time();
    if (client_limit_overridden()) {
        clear_calibration(pid, birth, deadline);
        return {};
    }

    const auto now = monotonic();
    const auto context = current_context();
    if (shared_backing || unknown_overlap_allocations) {
        sampled_confirmation = {};
        return {};
    }
    if (!context) {
        if (sampled_confirmation.observed) clear_calibration(pid, birth, deadline);
        return {};
    }
    uint64_t limit, host_pid, committed, managed, observed;
    const auto domain = clock_domain();
    {
        SharedLedger shared(deadline);
        auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
        if (!owner || owner->pending) return {};
        observed = confirmation_valid(shared, *owner, confirmation_time(), domain);
        if (!observed) return {};
        limit = shared.data->limit;
        host_pid = owner->mps_host_pid;
        committed = owner->committed;
        managed = owner->managed;
    }
    if (!force && context == sampled_context && now >= last_sample && now - last_sample < 10000000 &&
        observed == sampled_confirmation.observed && host_pid == sampled_confirmation.host_pid)
        return sampled_confirmation;

    static auto query = driver_symbol<decltype(&cuMemGetInfo_v2)>("cuMemGetInfo_v2");
    size_t free_bytes{}, total_bytes{};
    if (!current_integrated_device() || !query || query(&free_bytes, &total_bytes) != CUDA_SUCCESS ||
        free_bytes > limit || free_bytes > total_bytes || committed < managed || client_limit_overridden()) {
        clear_calibration(pid, birth, deadline);
        return {};
    }
    const auto used = limit - free_bytes;
    const auto overlap = committed - managed;
    SharedLedger shared(deadline);
    auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
    if (!owner || owner->mps_host_pid != host_pid || owner->pending ||
        confirmation_valid(shared, *owner, confirmation_time(), domain) != observed ||
        owner->committed != committed || owner->managed != managed) return {};
    owner->calibration = used > overlap ? used - overlap : 0;
    last_sample = now;
    sampled_context = context;
    sampled_confirmation = {observed, host_pid};
    return sampled_confirmation;
}

struct Forward {
    Forward() { in_native = true; }
    ~Forward() { in_native = false; }
};

void mark_pending_refund(Record& record) {
    if (record.state != RecordState::pending_refund) {
        record.state = RecordState::pending_refund;
        ++pending_refund_allocations;
    }
}

bool refund(Record& record, const AdmissionDeadline* deadline = nullptr) {
    if (update(record.bytes, record.managed, Change::release, {}, false, Backing::unchanged, deadline) ==
        CUDA_SUCCESS) {
        if (record.unknown_overlap) --unknown_overlap_allocations;
        if (record.state == RecordState::pending_refund) --pending_refund_allocations;
        record = {};
        return true;
    }
    return false;
}

void retry_pending_refunds(const AdmissionDeadline* deadline = nullptr) {
    if (!pending_refund_allocations) return;
    for (auto& record : pointers) {
        if (!record.bytes || record.state != RecordState::pending_refund) continue;
        if (deadline && AdmissionClock::now() >= *deadline) break;
        refund(record, deadline);
        if (!pending_refund_allocations) break;
    }
}

template<class Records, class Call, class Key>
CUresult tracked_allocate(Records& records, size_t bytes, Call call, Key get_key,
                          AllocationPath path = AllocationPath::unknown_overlap) {
    if (in_native || !bytes) return call();
    const auto deadline = AdmissionClock::now() + registration_budget;
    std::unique_lock<std::timed_mutex> guard(local, std::defer_lock);
    if (!guard.try_lock_until(deadline)) return CUDA_ERROR_NOT_INITIALIZED;
    if (&records == &pointers && pending_refund_allocations) {
        retry_pending_refunds(&deadline);
        if (AdmissionClock::now() >= deadline) return CUDA_ERROR_NOT_INITIALIZED;
    }
    Record* empty = nullptr;
    for (auto& record : records) if (!record.bytes) { empty = &record; break; }
    if (!empty) return CUDA_ERROR_OUT_OF_MEMORY;
    Forward forward;
    const auto confirmation = sample(false, &deadline);
    const bool managed = path == AllocationPath::managed;
    const bool unknown = path == AllocationPath::unknown_overlap;
    const bool pool = path == AllocationPath::pool;
    auto rc = admit(bytes, managed, Change::reserve,
                    path == AllocationPath::ordinary ? confirmation : MPSConfirmation{},
                    pool ? Backing::attempt : Backing::unchanged, deadline);
    if (rc != CUDA_SUCCESS) return rc;
    rc = call();
    if (rc == CUDA_SUCCESS) {
        *empty = {get_key(), bytes};
        empty->managed = managed;
        empty->unknown_overlap = unknown;
        empty->state = RecordState::active;
        if (unknown) ++unknown_overlap_allocations;
        empty->context = current_context();
        auto accounted = update(bytes, managed, Change::commit, {}, unknown,
                                pool ? Backing::preserved : Backing::unchanged);
        if (accounted != CUDA_SUCCESS) return accounted;
        sample();
    } else {
        update(bytes, managed, Change::rollback, {}, false,
               pool ? failed_backing(rc) : Backing::unchanged);
    }
    return rc;
}

template<class Call>
CUresult tracked_shared_backing(Call call) {
    if (in_native) return call();
    const auto deadline = AdmissionClock::now() + registration_budget;
    std::unique_lock<std::timed_mutex> guard(local, std::defer_lock);
    if (!guard.try_lock_until(deadline)) return CUDA_ERROR_NOT_INITIALIZED;
    Forward forward;
    auto rc = admit(0, false, Change::backing, {}, Backing::attempt, deadline);
    if (rc != CUDA_SUCCESS) return rc;
    rc = call();
    const auto result = rc == CUDA_SUCCESS ? Backing::preserved : failed_backing(rc);
    if (result == Backing::preserved) shared_backing = true;
    const auto accounted = update(0, false, Change::backing, {}, false, result);
    return rc == CUDA_SUCCESS ? accounted : rc;
}

template<class Records>
Record* find_record(Records& records, uint64_t key) {
    for (auto& r : records) if (r.bytes && r.key == key) return &r;
    return nullptr;
}

Record* find_active_pointer(CUdeviceptr ptr) {
    if (!ptr) return nullptr;
    for (auto& record : pointers) {
        // A reused address can still have older releases waiting for synchronization or refund.
        if (record.bytes && record.state == RecordState::active && record.key == ptr) return &record;
    }
    return nullptr;
}

template<class Call>
CUresult async_free(CUdeviceptr ptr, CUstream stream, bool per_thread, Call call) {
    if (in_native) return call();
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = call();
    if (rc == CUDA_SUCCESS) if (auto* r = find_active_pointer(ptr)) {
        r->pending_stream = stream;
        r->per_thread = per_thread;
        r->pending_thread = current_thread_instance();
        r->sequence = ++seq;
        r->state = RecordState::pending_free;
    }
    return rc;
}

template<class Call>
CUresult sync(CUstream stream, bool context, bool per_thread, Call call) {
    if (in_native) return call();
    uint64_t through;
    {
        std::lock_guard<std::timed_mutex> guard(local);
        through = seq;
    }
    Forward forward;
    auto rc = call();
    if (rc != CUDA_SUCCESS) return rc;
    std::lock_guard<std::timed_mutex> guard(local);
    const auto synchronized_context = current_context();
    const auto thread_id = per_thread ? current_thread_instance() : 0;
    for (auto& r : pointers) {
        if (!r.bytes) continue;
        if (r.state == RecordState::pending_free) {
            bool matches_stream = r.pending_stream == stream && r.per_thread == per_thread &&
                                  (!per_thread || (r.pending_thread && r.pending_thread == thread_id));
            if (same_valid_context(r.context, synchronized_context) && r.sequence && r.sequence <= through &&
                (context || matches_stream)) {
                mark_pending_refund(r);
                refund(r);
            }
        } else if (r.state == RecordState::pending_refund) {
            refund(r);
        }
    }
    sample(pending_kernel_refresh);
    pending_kernel_refresh = false;
    return rc;
}
}

#define LOAD(name) static const auto native = driver_symbol<decltype(&name)>(#name); \
    if (!native) return CUDA_ERROR_NOT_SUPPORTED

extern "C" CUresult CUDAAPI cuMemAlloc_v2(CUdeviceptr* ptr, size_t bytes) {
    LOAD(cuMemAlloc_v2);
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes); }, [&]{ return *ptr; }, AllocationPath::ordinary);
}
extern "C" CUresult CUDAAPI cuMemAllocManaged(CUdeviceptr* ptr, size_t bytes, unsigned flags) {
    LOAD(cuMemAllocManaged);
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, flags); }, [&]{ return *ptr; }, AllocationPath::managed);
}
extern "C" CUresult CUDAAPI cuMemFree_v2(CUdeviceptr ptr) {
    LOAD(cuMemFree_v2);
    if (in_native) return native(ptr);
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = native(ptr);
    if (rc == CUDA_SUCCESS) {
        if (auto* r = find_active_pointer(ptr)) {
            mark_pending_refund(*r);
            refund(*r);
        }
        sample();
    }
    return rc;
}
#define WRAP_ASYNC_ALLOC(name) \
extern "C" CUresult CUDAAPI name(CUdeviceptr* ptr, size_t bytes, CUstream s) { \
    LOAD(name); \
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, s); }, [&]{ return *ptr; }, AllocationPath::pool); \
}
WRAP_ASYNC_ALLOC(cuMemAllocAsync)
WRAP_ASYNC_ALLOC(cuMemAllocAsync_ptsz)
#define WRAP_POOL_ALLOC(name) \
extern "C" CUresult CUDAAPI name(CUdeviceptr* ptr, size_t bytes, CUmemoryPool pool, CUstream s) { \
    LOAD(name); \
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, pool, s); }, [&]{ return *ptr; }, AllocationPath::pool); \
}
WRAP_POOL_ALLOC(cuMemAllocFromPoolAsync)
WRAP_POOL_ALLOC(cuMemAllocFromPoolAsync_ptsz)

extern "C" CUresult CUDAAPI cuMemFreeAsync(CUdeviceptr ptr, CUstream s) {
    LOAD(cuMemFreeAsync);
    return async_free(ptr, s, s == CU_STREAM_PER_THREAD, [&]{ return native(ptr, s); });
}
extern "C" CUresult CUDAAPI cuMemFreeAsync_ptsz(CUdeviceptr ptr, CUstream s) {
    LOAD(cuMemFreeAsync_ptsz);
    return async_free(ptr, s ? s : CU_STREAM_PER_THREAD, !s || s == CU_STREAM_PER_THREAD, [&]{ return native(ptr, s); });
}
extern "C" CUresult CUDAAPI cuStreamSynchronize(CUstream s) {
    LOAD(cuStreamSynchronize);
    return sync(s, false, s == CU_STREAM_PER_THREAD, [&]{ return native(s); });
}
extern "C" CUresult CUDAAPI cuStreamSynchronize_ptsz(CUstream s) {
    LOAD(cuStreamSynchronize_ptsz);
    return sync(s ? s : CU_STREAM_PER_THREAD, false, !s || s == CU_STREAM_PER_THREAD, [&]{ return native(s); });
}
extern "C" CUresult CUDAAPI cuCtxSynchronize() {
    LOAD(cuCtxSynchronize);
    return sync(nullptr, true, false, [&]{ return native(); });
}

extern "C" CUresult CUDAAPI cuMemCreate(CUmemGenericAllocationHandle* h, size_t bytes,
                                        const CUmemAllocationProp* prop, unsigned long long flags) {
    LOAD(cuMemCreate);
    const bool known = prop && prop->type == CU_MEM_ALLOCATION_TYPE_PINNED &&
                       prop->location.type == CU_MEM_LOCATION_TYPE_DEVICE && prop->location.id == 0 &&
                       prop->requestedHandleTypes == CU_MEM_HANDLE_TYPE_NONE && !flags;
    return tracked_allocate(handles, bytes, [&]{ return native(h, bytes, prop, flags); }, [&]{ return *h; },
                            known ? AllocationPath::known_overlap : AllocationPath::unknown_overlap);
}
extern "C" CUresult CUDAAPI cuMemMap(CUdeviceptr p, size_t bytes, size_t offset,
                                     CUmemGenericAllocationHandle h, unsigned long long flags) {
    LOAD(cuMemMap);
    if (in_native) return native(p, bytes, offset, h, flags);
    std::lock_guard<std::timed_mutex> guard(local);
    auto* record = find_record(handles, h);
    Mapping* empty = nullptr;
    if (record) {
        for (auto& m : mappings) if (!m.bytes) { empty = &m; break; }
        if (!empty) return CUDA_ERROR_OUT_OF_MEMORY;
    }
    Forward forward;
    auto rc = native(p, bytes, offset, h, flags);
    if (!rc && empty) {
        *empty = {p, bytes, h};
        ++record->maps;
    }
    return rc;
}
extern "C" CUresult CUDAAPI cuMemUnmap(CUdeviceptr p, size_t bytes) {
    LOAD(cuMemUnmap);
    if (in_native) return native(p, bytes);
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = native(p, bytes);
    if (!rc) for (auto& m : mappings) if (m.bytes == bytes && m.address == p) {
        if (auto* r = find_record(handles, m.handle)) {
            if (--r->maps == 0 && r->released) refund(*r);
        }
        m = {};
        break;
    }
    return rc;
}
extern "C" CUresult CUDAAPI cuMemRelease(CUmemGenericAllocationHandle h) {
    LOAD(cuMemRelease);
    if (in_native) return native(h);
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = native(h);
    if (!rc) if (auto* r = find_record(handles, h)) {
        r->released = true;
        if (!r->maps) refund(*r);
    }
    return rc;
}

extern "C" CUresult CUDAAPI cuMemPoolTrimTo(CUmemoryPool pool, size_t bytes) {
    LOAD(cuMemPoolTrimTo);
    if (in_native) return native(pool, bytes);
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = native(pool, bytes);
    if (rc == CUDA_SUCCESS) sample(true);
    return rc;
}

extern "C" CUresult CUDAAPI cuCtxSetLimit(CUlimit limit, size_t bytes) {
    LOAD(cuCtxSetLimit);
    if (in_native) return native(limit, bytes);
    std::lock_guard<std::timed_mutex> guard(local);
    Forward forward;
    auto rc = native(limit, bytes);
    if (rc == CUDA_SUCCESS) sample(true);
    return rc;
}

extern "C" CUresult CUDAAPI cuMemExportToShareableHandle(void* fd, CUmemGenericAllocationHandle handle,
                                                         CUmemAllocationHandleType kind, unsigned long long flags) {
    LOAD(cuMemExportToShareableHandle);
    return tracked_shared_backing([&]{ return native(fd, handle, kind, flags); });
}

extern "C" CUresult CUDAAPI cuMemImportFromShareableHandle(CUmemGenericAllocationHandle* handle, void* fd,
                                                           CUmemAllocationHandleType kind) {
    LOAD(cuMemImportFromShareableHandle);
    return tracked_shared_backing([&]{ return native(handle, fd, kind); });
}

extern "C" CUresult CUDAAPI cuLaunchKernel_ptsz(CUfunction, unsigned, unsigned, unsigned,
                                                  unsigned, unsigned, unsigned, unsigned,
                                                  CUstream, void**, void**);

#define WRAP_LAUNCH(name) \
extern "C" CUresult CUDAAPI name(CUfunction f, unsigned gx, unsigned gy, unsigned gz, \
                                  unsigned bx, unsigned by, unsigned bz, unsigned sm, \
                                  CUstream stream, void** params, void** extra) { \
    LOAD(name); \
    if (in_native) return native(f, gx, gy, gz, bx, by, bz, sm, stream, params, extra); \
    std::lock_guard<std::timed_mutex> guard(local); \
    Forward forward; \
    auto rc = native(f, gx, gy, gz, bx, by, bz, sm, stream, params, extra); \
    if (rc == CUDA_SUCCESS && known_kernels.insert(f).second) pending_kernel_refresh = true; \
    return rc; \
}
WRAP_LAUNCH(cuLaunchKernel)
WRAP_LAUNCH(cuLaunchKernel_ptsz)

namespace {
void* hook(const char* name) {
#define MATCH(symbol) if (!std::strcmp(name, #symbol)) return reinterpret_cast<void*>(&symbol)
    MATCH(cuGetProcAddress);
    MATCH(cuGetProcAddress_v2);
    MATCH(cuMemAlloc_v2);
    MATCH(cuMemFree_v2);
    MATCH(cuMemAllocManaged);
    MATCH(cuMemAllocAsync);
    MATCH(cuMemAllocAsync_ptsz);
    MATCH(cuMemAllocFromPoolAsync);
    MATCH(cuMemAllocFromPoolAsync_ptsz);
    MATCH(cuMemFreeAsync);
    MATCH(cuMemFreeAsync_ptsz);
    MATCH(cuStreamSynchronize);
    MATCH(cuStreamSynchronize_ptsz);
    MATCH(cuCtxSynchronize);
    MATCH(cuMemCreate);
    MATCH(cuMemMap);
    MATCH(cuMemUnmap);
    MATCH(cuMemRelease);
    MATCH(cuMemPoolTrimTo);
    MATCH(cuCtxSetLimit);
    MATCH(cuMemExportToShareableHandle);
    MATCH(cuMemImportFromShareableHandle);
    MATCH(cuLaunchKernel);
    MATCH(cuLaunchKernel_ptsz);
#undef MATCH
    return nullptr;
}

void wrap(const char* name, int version, cuuint64_t flags, void** ptr) {
    if (!ptr || !*ptr) return;
    if (version >= 3020 && !std::strcmp(name, "cuMemAlloc")) name = "cuMemAlloc_v2";
    if (version >= 3020 && !std::strcmp(name, "cuMemFree")) name = "cuMemFree_v2";
    if (flags == CU_GET_PROC_ADDRESS_PER_THREAD_DEFAULT_STREAM) {
        if (!std::strcmp(name, "cuLaunchKernel")) name = "cuLaunchKernel_ptsz";
        if (!std::strcmp(name, "cuMemAllocAsync")) name = "cuMemAllocAsync_ptsz";
        if (!std::strcmp(name, "cuMemAllocFromPoolAsync")) name = "cuMemAllocFromPoolAsync_ptsz";
        if (!std::strcmp(name, "cuMemFreeAsync")) name = "cuMemFreeAsync_ptsz";
        if (!std::strcmp(name, "cuStreamSynchronize")) name = "cuStreamSynchronize_ptsz";
    }
    if (auto replacement = hook(name)) *ptr = replacement;
}
}

#ifndef JETSON_QUOTA_HOOK_TESTING
extern "C" void* dlsym(void* handle, const char* name) noexcept {
    const auto lookup = libc_lookup();
    void* address = lookup ? lookup(handle, name) : nullptr;
    if (address) if (auto replacement = hook(name)) return replacement;
    return address;
}
#endif
extern "C" CUresult CUDAAPI cuGetProcAddress(const char* name, void** ptr, int ver, cuuint64_t flags) {
    LOAD(cuGetProcAddress);
    const auto rc = native(name, ptr, ver, flags);
    if (!rc) wrap(name, ver, flags, ptr);
    return rc;
}
extern "C" CUresult CUDAAPI cuGetProcAddress_v2(const char* name, void** ptr, int ver, cuuint64_t flags,
                                               CUdriverProcAddressQueryResult* query) {
    LOAD(cuGetProcAddress_v2);
    const auto rc = native(name, ptr, ver, flags, query);
    if (!rc) wrap(name, ver, flags, ptr);
    return rc;
}
