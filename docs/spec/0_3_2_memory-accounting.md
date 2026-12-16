# 0.3.2 CUDA API 的计量与边界

上级 [0.3 CUDA Hook](0_3_cuda-hook.md)

| 路径 | 首版处理与现有证据 |
| --- | --- |
| 普通同步分配 | 对 `cuMemAlloc_v2` 和 `cuMemFree_v2` 等已兼容入口进行预扣和归还。Hook 处理 CUDA Runtime 动态查询 Driver API 的路径。双进程、并发争抢及驱动分配失败回滚已在 Orin 实测。 |
| Async 与显存池 | 以逻辑申请字节预扣。`cudaFreeAsync` 入队时仍计入，原型在观测到相应同步完成后归还。进一步验收事件、stream 销毁和 Graph 下的完成判定。池的 `reserved` 单独记录。已确认由 MPS 计入的池保留量参与校准去重。逻辑用量归还和 backing 释放按照各自的完成条件计量。 |
| 池的保留与自动回收 | 实测默认 release threshold 为 `0` 时，默认池和自建池在释放后的 stream 同步点从 96 MiB 自动降到 0，直连和 MPS 均通过。阈值设为 `UINT64_MAX` 时同步后仍保留 96 MiB，两套池曾同时保留 192 MiB，而 Hook 仅计 80 MiB。首版读回并记录池阈值和保留量，不在每次释放时无条件发起 trim。 [CUDA 12.6 显存池属性](https://docs.nvidia.com/cuda/archive/12.6.3/cuda-runtime-api/group__CUDART__MEMORY__POOLS.html) |
| 非共享 VMM | 在 `cuMemCreate` 时预扣物理分配所请求的大小。实测先释放 handle 但仍存在映射时继续记账，直到最后已覆盖的映射解除才归还。部分 unmap、额外引用和未覆盖路径须单独验收。 |
| IPC / VMM FD | 当前板上经典 IPC 的跨进程导入失败。VMM FD 可跨进程共享，同时存在重复计量和引用释放问题。首版校准适用于已确认不依赖该共享路径的受控镜像。详见 [VMM IPC 的计量](#vmm-ipc-的计量)。 |
| Managed Memory | 按已拦截的申请字节作为 Hook 独立分项计入容器额度，单进程也同步检查。当前 Orin 的旧版 MPS 上限为 128 MiB 时，实测客户端仍能申请并写入 160 MiB Managed Memory。Managed 的物理驻留单独记录。 |

应用级限额的前提是受控镜像及覆盖范围。业务 CUDA 路径如果未经过 Hook，则不进入应用账本。在 Tegra 上要考虑 MPS 连接失败后的直接 CUDA 路径，因此未确认连接前仍需 Hook 执行已覆盖 API 的限制。对显存池 backing、跨进程共享 backing 与驱动内部开销的实际物理占用实施硬隔离，归入[后续物理显存硬隔离验收](0_4_validation.md#后续物理显存硬隔离验收)。 [NVIDIA MPS 客户端连接](https://docs.nvidia.com/deploy/mps/latest/architecture.html#client-attach-detach) · [NVIDIA Tegra 计算模式限制](https://docs.nvidia.com/deploy/mps/latest/when-to-use-mps.html#gpu-compute-modes)

## MPS 校准与去重

客户端在自身 CUDA Context 中读取 `cudaMemGetInfo().free`。用实际生效的每进程 MPS 配额 `L` 减去同一 GPU 的 `free` 得到 `M`，即该客户端的 MPS 额度消耗。生效配额须考虑 Server 设置和客户端收紧值。仅接收已确认连接到本租约 MPS Server、额度已知且采样可以归因于该进程配额的读数。连接回退、有效配额未知或异常读数均标记为校准不可用。 [NVIDIA MPS 显存额度与 cudaMemGetInfo](https://docs.nvidia.com/dynamo/many-model-serving/per-gpu-compute-and-memory-limits-with-mps)

校准项按 **租约代次、进程身份、物理 GPU** 唯一标识。进程身份使用宿主机 PID 与启动时间，物理 GPU 使用稳定设备标识。CUDA Context、容器内设备 ordinal 和采样次数均不产生额外计量项。同一进程的多个 Context 只保留同一 GPU 的一个有效快照，旧快照由新的有效快照替换。退出的进程按节点对账规则处理，在确认 MPS 客户端断开及旧持有关系结束后移除校准项。

在一致的采样点，`H_overlap` 是该进程 Hook 已提交用量中、已由 `M` 计入的字节。例如普通分配、仍活跃的池分配和符合边界的非共享 VMM 分配。校准补记为 `max(0, M - H_overlap)`，用于补充 Context、kernel 本地内存和池保留量等开销。因此合并时保留 Hook 的已提交用量，只额外累加每个进程与 GPU 的净补记。若读数与已确认的重叠范围不一致，应先核对数据，不能用差额抹掉 Hook 已提交用量。

### 保留 Hook 同步预扣

每次受支持的分配在共享账本锁内完成登记和同步预扣，再调用真实 CUDA 分配。需要由 Hook 执行限额时，按照[单进程与多进程规则](0_3_1_quota-switching.md)在同一把锁内检查预计用量。单进程仅记账时，预扣用于记录在途用量并支持并发切换。失败时回滚，成功后把预扣转为已提交用量。合计检查时保留三项，分别是 **Hook 当前已提交用量、正在执行的预扣、有效的 MPS 校准补记**。校准只更新补记项。释放按同步、异步或引用生命周期归还对应的 Hook 额度。

采样须将 `free` 和 `H_overlap` 对齐到同一进程和 GPU 的一致状态。对跨越申请、释放或异步状态变化的样本丢弃并重试，尚未提交的预扣不用于推导 `H_overlap`。缺少有效样本时继续执行原有 Hook 和 MPS 限额，并标记 MPS 校准不可用。这个补记机制用于应用级额度校准，物理显存硬隔离仍有独立验收。

### 校准触发与时效

1. **初始采样。** CUDA Context 初始化并确认接入本租约的 MPS Server、已知生效额度后，建立该进程与 GPU 的首个有效快照。
2. **周期采样。** 首版从约 **10 ms** 的常规刷新间隔起步，到期后在下一个可验证的安全点采样，例如同步分配操作完成后或应用已有的 stream 同步完成后。时间间隔用作采样节流，安全点稀少时允许样本晚于该间隔。申请和释放路径继续同步记账和预扣。
3. **关键事件刷新。** Context 创建或销毁、可能增加内部开销的首次 kernel 执行或模块装载、线程栈限制变更，以及显存池 trim 等事件使相关快照待刷新。在相关操作完成后优先在一致点刷新，关键事件可越过常规间隔。接近配额且样本待刷新时，取得一致的新读数后再判断，或者按可确认的保守额度处理。

采样在共享账本锁外调用 CUDA 接口。提交补记时，在锁内复核采样前后申请、释放和异步完成状态的一致性，只发布匹配当前租约代次和进程身份的样本。校准只更新补记，不归还已提交用量或在途预扣。独立线程若用于采样，需要绑定已有的 CUDA Context 并通过同样的一致性检查。首版优先利用业务线程已有的安全点。周期补记之间仍可能有驱动内部开销尚未入账的窗口。

### 显存池复用的已知限制

池内分配释放并完成后，Hook 会归还逻辑用量。若池继续保留 backing，MPS 仍可能计入这部分额度，可归因且可去重的保留量会留在校准补记中。后续对同一池的 `cudaMallocAsync` 申请仍按请求字节同步预扣。接近配额时，即使该池原本可以复用已有 backing 且无需增加实际占用，Hook 也可能在调用 CUDA 前返回 OOM。

板上实测已观察到释放后池仍保留 backing，提前 OOM 是由当前预扣规则推导的可能行为。识别同池复用并抵扣这部分预扣属于后续优化，不纳入首版开发和验收。

### Managed Memory 的计量

在当前 Jetson Orin 和旧版 MPS 的已验证组合上，`cudaMallocManaged` 的申请字节计入 Hook 的已提交用量，不放入 `H_overlap`，也不在合计时额外加第二次。单个 CUDA 进程的首笔 Managed 请求触发 Hook 合计检查。Managed 用量或预扣存在期间，该进程其余已覆盖的申请也检查合计额度。若后续平台行为有变化，应重新验证 Managed 分配是否已计入 MPS 读数，再调整重叠分类。物理驻留量单独记录。

### VMM IPC 的计量

以同一物理分配为单位跟踪 VMM IPC 的记账和生命周期。实际共享 FD 或句柄可能被导入多个进程，按 PID 和 GPU 去重仍会重复计量。要支持这条路径，需在创建或导出时关联稳定的分配标识，在导入、映射、解除映射及释放时跟踪引用，最后一个保留 backing 的引用释放后才能归还对应额度。容器间共享的额度归属另行定义。

首版 MPS 校准范围为非共享分配。启用校准的受控镜像应确认不依赖 VMM IPC。发现无法确认归属或去重的共享分配时，对受影响的汇总标记 MPS 校准不可用，有覆盖的 Hook 路径继续执行同步预扣。完整的跨进程引用计量仍待实现和验收。

## 多进程校准实测

Jetson Orin NX、CUDA 12.6、旧版 MPS 12060。两个 CUDA 进程在同一容器内连接同一个 MPS Server。两边分别使用 384 MiB、分别使用 512 MiB，以及在 384 MiB Server 上仅将 A 收紧至 256 MiB，三种配额组合各重复两轮。全程核对客户端身份，在同步后的阶段对齐读取。MPS 校准读数按每进程实际生效额度计算。

| 场景 | 实测结果 |
| --- | --- |
| 两个进程初始化 Context | MPS 各计 31.36 MiB，合计 62.73 MiB。Hook 为 0。 |
| A 执行使用 8 KiB/线程本地内存的 kernel | A 的 MPS 额度消耗增加 84.06 MiB。B 的读数和 Hook 账本均无该增量。 |
| B 的异步池申请 80 MiB | MPS 计入 96 MiB 池保留量，Hook 先计 80 MiB。释放并同步后，Hook 归还 80 MiB，MPS 的 96 MiB 持续到 trim。 |
| 普通分配、池、kernel 与 Managed 的混合阶段 | MPS 汇总 354.79 MiB，Hook 合计 192 MiB，其中重叠 112 MiB，Managed 单独记账 80 MiB。直接相加会得到 546.79 MiB，去重后为 434.79 MiB。 |
| 单进程在同一 GPU 上创建两个 Context | 从两个 Context 读取的该进程配额消耗均为 174.73 MiB，只计一次。 |
| 两个进程共享同一 80 MiB VMM backing | 导出方和导入方的 MPS 额度各增加 80 MiB。导出方释放后，导入方仍可访问数据，且仍计入 80 MiB。 |
| A 退出 | MPS 客户端列表确认 A 断开后，汇总仅保留 B 的 31.36 MiB。 |

板上报告、复现命令与原始数据位于 `/home/nvidia/shouren/mps-legacy-20261214-4j4EQn/cal.ZSA2pL/report.md`。

## 采样开销与触发时机实测

当前 Orin 上，MPS 下独立调用 `cudaMemGetInfo()` 的 P50 为 **0.99 μs**，P99 为 **1.06 μs**。同一临时 Hook 关闭日志后用 1 MiB 申请和释放做五轮基准，异步路径每 32 对操作同步一次。相对无采样组，每次申请和释放都调用的同步路径中位数增加 **0.87%**，异步路径增加 **9.79%**。约 10 ms 安全点采样时，两条路径的变化均在本次测试波动范围内，异步路径为 **+0.22%**。绑定既有 Context 的 10 ms 独立线程在这组连续同步分配压力下没有得到可提交的样本。

双进程试验中，A 的 kernel 使 MPS 补记增加 **84.06 MiB**。为重现周期采样窗口，试验将下一次刷新延后约 150 ms，B 在旧样本下申请 64 MiB 成功，刷新后相同请求返回 OOM。在 A 的 kernel 完成后先做事件刷新，再放行 B 的申请，首次 64 MiB 请求即被拒绝。两组刷新后均验证了剩余额度内的同步预扣。

板上报告位于 `/home/nvidia/shouren/mps-legacy-20261214-4j4EQn/periodic.60VQBq/report.md`。

释放与异常退出的节点对账规则见 [0.2.1 Server 租约、生命周期与回收](0_2_1_server-lifecycle.md)。
