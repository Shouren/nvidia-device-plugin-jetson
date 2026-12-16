#include <cuda.h>
#include "ledger.hpp"
#include <array>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <limits>
#include <pthread.h>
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
extern "C" CUresult CUDAAPI cuGetProcAddress(const char*, void**, int, cuuint64_t);
extern "C" CUresult CUDAAPI cuMemAllocAsync_ptsz(CUdeviceptr*, size_t, CUstream);
extern "C" CUresult CUDAAPI cuMemAllocFromPoolAsync_ptsz(CUdeviceptr*, size_t, CUmemoryPool, CUstream);
extern "C" CUresult CUDAAPI cuMemFreeAsync_ptsz(CUdeviceptr, CUstream);
extern "C" CUresult CUDAAPI cuStreamSynchronize_ptsz(CUstream);

namespace {
using Lookup = void* (*)(void*, const char*);

Lookup libc_lookup() {
    static auto lookup = reinterpret_cast<Lookup>(dlvsym(RTLD_NEXT, "dlsym", "GLIBC_2.17"));
    return lookup;
}

template<class Function>
Function driver_symbol(const char* name) {
    static void* driver = dlopen("libcuda.so.1", RTLD_NOW | RTLD_LOCAL);
    auto lookup = libc_lookup();
    return driver && lookup ? reinterpret_cast<Function>(lookup(driver, name)) : nullptr;
}

uint64_t birth_time() {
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
}

uint64_t monotonic() {
    timespec now{};
    if (clock_gettime(CLOCK_MONOTONIC, &now)) return 0;
    return uint64_t(now.tv_sec) * 1000000000 + uint64_t(now.tv_nsec);
}

class SharedLedger {
public:
    SharedLedger() {
        const char* path = std::getenv("JETSON_CUDA_QUOTA_FILE");
        if (!path || !*path) return;
        fd = open(path, O_RDWR | O_CLOEXEC | O_NOFOLLOW);
        if (fd < 0) return;
        int locked;
        do { locked = flock(fd, LOCK_EX); } while (locked < 0 && errno == EINTR);
        struct stat info{};
        if (locked || fstat(fd, &info) || !S_ISREG(info.st_mode) ||
            info.st_size != sizeof(Ledger)) return;
        void* mapping = mmap(nullptr, sizeof(Ledger), PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
        if (mapping == MAP_FAILED) return;
        data = static_cast<Ledger*>(mapping);
        if (data->version != 1 || !data->limit) {
            munmap(data, sizeof(Ledger));
            data = nullptr;
        }
    }
    ~SharedLedger() {
        if (data) munmap(data, sizeof(Ledger));
        if (fd >= 0) close(fd);
    }
    SharedLedger(const SharedLedger&) = delete;
    SharedLedger& operator=(const SharedLedger&) = delete;

    Ledger* data{};

private:
    int fd{-1};
};

ProcessUsage* process(Ledger& ledger, uint64_t pid, uint64_t birth) {
    for (auto& slot : ledger.processes)
        if (slot.pid == pid && slot.birth == birth) return &slot;
    return nullptr;
}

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

enum class Change { reserve, commit, rollback, release };

bool attached(const ProcessUsage& owner) {
    return owner.mps_host_pid && (owner.mps_host_pid >> 63) == 0;
}

CUresult update(size_t bytes, bool managed, Change change) {
    SharedLedger shared;
    if (!shared.data) return CUDA_ERROR_NOT_INITIALIZED;
    auto& ledger = *shared.data;
    const auto pid = uint64_t(getpid());
    const auto birth = birth_time();
    if (!birth) return CUDA_ERROR_NOT_INITIALIZED;
    auto* owner = process(ledger, pid, birth);
    if (!owner && change == Change::reserve) {
        for (auto& slot : ledger.processes) {
            if (slot.pid) continue;
            slot = {};
            slot.pid = pid;
            slot.birth = birth;
            slot.heartbeat = monotonic();
            pthread_t thread;
            if (pthread_create(&thread, nullptr, heartbeat, nullptr)) {
                slot = {};
                return CUDA_ERROR_NOT_INITIALIZED;
            }
            pthread_detach(thread);
            owner = &slot;
            break;
        }
    }
    if (!owner) return CUDA_ERROR_NOT_INITIALIZED;
    switch (change) {
    case Change::reserve: {
        unsigned owners = 0;
        __uint128_t used = 0;
        for (auto& slot : ledger.processes) {
            if (!slot.pid) continue;
            ++owners;
            used += __uint128_t(slot.committed) + slot.pending + slot.calibration;
        }
        bool enforce = owners > 1 || managed || owner->managed || !attached(*owner);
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
    }
    return CUDA_SUCCESS;
}

struct Record {
    uint64_t key{};
    size_t bytes{};
    CUstream pending_stream{};
    uint64_t sequence{};
    unsigned maps{};
    bool released{};
    bool managed{};
    CUcontext context{};
    pthread_t pending_thread{};
    bool per_thread{};
};
struct Mapping {
    CUdeviceptr address{};
    size_t bytes{};
    CUmemGenericAllocationHandle handle{};
};
std::mutex local;
std::array<Record, 4096> pointers{};
std::array<Record, 4096> handles{};
std::array<Mapping, 4096> mappings{};
uint64_t seq = 0;
thread_local bool in_native = false;
uint64_t last_sample = 0;
CUcontext sampled_context = nullptr;
std::unordered_set<CUfunction> known_kernels;
bool pending_kernel_refresh = false;
bool shared_backing = false;

void invalidate_shared_backing() {
    shared_backing = true;
    SharedLedger shared;
    auto* owner = shared.data ? process(*shared.data, getpid(), birth_time()) : nullptr;
    if (owner) owner->calibration = 0;
}

CUcontext current_context() {
    static auto current = driver_symbol<decltype(&cuCtxGetCurrent)>("cuCtxGetCurrent");
    CUcontext context{};
    if (current) current(&context);
    return context;
}

void sample(bool force = false) {
    const auto now = monotonic();
    const auto context = current_context();
    if (shared_backing || !context || (!force && context == sampled_context && now - last_sample < 10000000)) return;
    last_sample = now;
    sampled_context = context;
    const auto pid = uint64_t(getpid());
    const auto birth = birth_time();
    uint64_t limit, host_pid, committed, managed;
    {
        SharedLedger shared;
        auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
        if (!owner || !attached(*owner) || owner->pending) return;
        // An application that supplies a tighter device limit is still metered
        // by the Hook. This sample cannot attribute its effective MPS limit.
        if (std::getenv("CUDA_MPS_PINNED_DEVICE_MEM_LIMIT")) {
            owner->calibration = 0;
            return;
        }
        limit = shared.data->limit;
        host_pid = owner->mps_host_pid;
        committed = owner->committed;
        managed = owner->managed;
    }
    static auto query = driver_symbol<decltype(&cuMemGetInfo_v2)>("cuMemGetInfo_v2");
    size_t free_bytes{}, total_bytes{};
    if (!query || query(&free_bytes, &total_bytes) || free_bytes > limit || committed < managed) return;
    const auto used = limit - free_bytes;
    const auto overlap = committed - managed;
    SharedLedger shared;
    auto* owner = shared.data ? process(*shared.data, pid, birth) : nullptr;
    if (!owner || owner->mps_host_pid != host_pid || owner->pending ||
        owner->committed != committed || owner->managed != managed) return;
    owner->calibration = used > overlap ? used - overlap : 0;
}

struct Forward {
    Forward() { in_native = true; }
    ~Forward() { in_native = false; }
};

template<class Records, class Call, class Key>
CUresult tracked_allocate(Records& records, size_t bytes, Call call, Key get_key, bool managed = false) {
    if (in_native || !bytes) return call();
    std::lock_guard<std::mutex> guard(local);
    Record* empty = nullptr;
    for (auto& record : records) if (!record.bytes) { empty = &record; break; }
    if (!empty) return CUDA_ERROR_OUT_OF_MEMORY;
    Forward forward;
    sample();
    auto rc = update(bytes, managed, Change::reserve);
    if (rc != CUDA_SUCCESS) return rc;
    rc = call();
    if (rc == CUDA_SUCCESS) {
        *empty = {get_key(), bytes};
        empty->managed = managed;
        empty->context = current_context();
        auto accounted = update(bytes, managed, Change::commit);
        if (accounted != CUDA_SUCCESS) return accounted;
        sample();
    } else {
        update(bytes, managed, Change::rollback);
    }
    return rc;
}

void refund(Record& record) {
    if (update(record.bytes, record.managed, Change::release) == CUDA_SUCCESS) record = {};
}
template<class Records>
Record* find_record(Records& records, uint64_t key) {
    for (auto& r : records) if (r.bytes && r.key == key) return &r;
    return nullptr;
}

template<class Call>
CUresult async_free(CUdeviceptr ptr, CUstream stream, bool per_thread, Call call) {
    if (in_native) return call();
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = call();
    if (rc == CUDA_SUCCESS) if (auto* r = find_record(pointers, ptr)) {
        r->pending_stream = stream;
        r->per_thread = per_thread;
        r->pending_thread = pthread_self();
        r->sequence = ++seq;
    }
    return rc;
}

template<class Call>
CUresult sync(CUstream stream, bool context, bool per_thread, Call call) {
    if (in_native) return call();
    uint64_t through;
    {
        std::lock_guard<std::mutex> guard(local);
        through = seq;
    }
    Forward forward;
    auto rc = call();
    if (rc != CUDA_SUCCESS) return rc;
    std::lock_guard<std::mutex> guard(local);
    const auto synchronized_context = current_context();
    for (auto& r : pointers) {
        bool matches_stream = r.pending_stream == stream && r.per_thread == per_thread &&
                              (!per_thread || pthread_equal(r.pending_thread, pthread_self()));
        if (r.bytes && r.sequence && r.sequence <= through && r.context == synchronized_context &&
            (context || matches_stream)) refund(r);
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
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes); }, [&]{ return *ptr; });
}
extern "C" CUresult CUDAAPI cuMemAllocManaged(CUdeviceptr* ptr, size_t bytes, unsigned flags) {
    LOAD(cuMemAllocManaged);
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, flags); }, [&]{ return *ptr; }, true);
}
extern "C" CUresult CUDAAPI cuMemFree_v2(CUdeviceptr ptr) {
    LOAD(cuMemFree_v2);
    if (in_native) return native(ptr);
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = native(ptr);
    if (rc == CUDA_SUCCESS) {
        if (auto* r = find_record(pointers, ptr)) refund(*r);
        sample();
    }
    return rc;
}
#define WRAP_ASYNC_ALLOC(name) \
extern "C" CUresult CUDAAPI name(CUdeviceptr* ptr, size_t bytes, CUstream s) { \
    LOAD(name); \
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, s); }, [&]{ return *ptr; }); \
}
WRAP_ASYNC_ALLOC(cuMemAllocAsync)
WRAP_ASYNC_ALLOC(cuMemAllocAsync_ptsz)
#define WRAP_POOL_ALLOC(name) \
extern "C" CUresult CUDAAPI name(CUdeviceptr* ptr, size_t bytes, CUmemoryPool pool, CUstream s) { \
    LOAD(name); \
    return tracked_allocate(pointers, bytes, [&]{ return native(ptr, bytes, pool, s); }, [&]{ return *ptr; }); \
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
    return tracked_allocate(handles, bytes, [&]{ return native(h, bytes, prop, flags); }, [&]{ return *h; });
}
extern "C" CUresult CUDAAPI cuMemMap(CUdeviceptr p, size_t bytes, size_t offset,
                                     CUmemGenericAllocationHandle h, unsigned long long flags) {
    LOAD(cuMemMap);
    if (in_native) return native(p, bytes, offset, h, flags);
    std::lock_guard<std::mutex> guard(local);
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
    std::lock_guard<std::mutex> guard(local);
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
    std::lock_guard<std::mutex> guard(local);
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
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = native(pool, bytes);
    if (rc == CUDA_SUCCESS) sample(true);
    return rc;
}

extern "C" CUresult CUDAAPI cuCtxSetLimit(CUlimit limit, size_t bytes) {
    LOAD(cuCtxSetLimit);
    if (in_native) return native(limit, bytes);
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = native(limit, bytes);
    if (rc == CUDA_SUCCESS) sample(true);
    return rc;
}

extern "C" CUresult CUDAAPI cuMemExportToShareableHandle(void* fd, CUmemGenericAllocationHandle handle,
                                                         CUmemAllocationHandleType kind, unsigned long long flags) {
    LOAD(cuMemExportToShareableHandle);
    if (in_native) return native(fd, handle, kind, flags);
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = native(fd, handle, kind, flags);
    if (rc == CUDA_SUCCESS) invalidate_shared_backing();
    return rc;
}

extern "C" CUresult CUDAAPI cuMemImportFromShareableHandle(CUmemGenericAllocationHandle* handle, void* fd,
                                                           CUmemAllocationHandleType kind) {
    LOAD(cuMemImportFromShareableHandle);
    if (in_native) return native(handle, fd, kind);
    std::lock_guard<std::mutex> guard(local);
    Forward forward;
    auto rc = native(handle, fd, kind);
    if (rc == CUDA_SUCCESS) invalidate_shared_backing();
    return rc;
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
    std::lock_guard<std::mutex> guard(local); \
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

extern "C" void* dlsym(void* handle, const char* name) noexcept {
    const auto lookup = libc_lookup();
    void* address = lookup ? lookup(handle, name) : nullptr;
    if (address) if (auto replacement = hook(name)) return replacement;
    return address;
}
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
