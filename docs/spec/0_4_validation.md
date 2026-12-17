# 0.4 验收与实测证据

上级 [0 整体目标](0_goal.md)

## 已完成的板上验证

- 非特权 Docker 接入独立的旧版 MPS Server，验证每客户端配置和正确的客户端路由。
- 无 NVML Hook 跨进程合计限额、并发预扣、CUDA 分配失败回滚和正常释放。覆盖原生 CUDA、MPS、Driver API、静态及动态 cudart。
- `cudaMallocAsync`、显式池、VMM 和 Managed 的逻辑配额。池的默认自动回收、高阈值保留与 IPC 引用的计量缺口。
- 从第 2 个进程开始合计检查、等到第 3 个进程的超额对照，以及完成 GPU 同步后被 SIGKILL 的节点侧回收。
- 六轮多进程 MPS 校准，验证 Context、kernel 本地内存和显存池保留量的补记，以及按进程和 GPU 去重、Managed Memory 独立计量和 VMM IPC 重复计量的反例。 [计量与边界](0_3_2_memory-accounting.md#mps-校准与去重)
- 五轮采样基准及双进程验证，覆盖逐次采样、10 ms 安全点采样、旧样本窗口和 kernel 完成后的事件刷新。 [采样实测](0_3_2_memory-accounting.md#采样开销与触发时机实测)
- Kubernetes v1.28 同容器进程槽位回收。63 个未运行退出回调的短命 worker 填满剩余槽位，节点恢复后完成按需回收，随后 100 个正常退出 worker 全部成功，长驻进程的 8 MiB 余额保持一致。板上报告为 `/home/nvidia/shouren/k8s-e2e.WuU5Kv/p01.RPkIgg/report.md`。

## 首版应用级 CUDA 显存配额验收

在 Kubernetes v1.28 的受控镜像中验收 `spec.containers` 中的业务容器。`spec.initContainers` 单独申请显存资源的场景不纳入首版验收。核心判据是同一容器的多个 CUDA 进程共享配额。需要由 Hook 执行限额时，按同步计量和当时有效的 MPS 校准补记检查预计用量，超限返回 OOM。核对采样窗口和配额余额变化后的重试结果。[显存池复用受限](0_3_2_memory-accounting.md#显存池复用的已知限制)作为已知限制记录，修复不属于首版验收。

1. 核对资源名覆盖、Capacity/Allocatable 和 `128` 与 `128Mi` 申请差异。确认空节点注册完成时 Server 数为 0，两个并发的有效容器子请求分别触发创建独立 MPS Server、Hook 配置和账本，且 Kubelet 将响应应用到正确容器。验证分配只依赖设备 ID，重试复用已确认的同一分配，失败按提交状态回滚。
2. 对实际业务镜像核对 Hook 进入点、MPS attach、跨进程合计 OOM、释放后重试、MPS 失联时 Hook 检查，以及单客户端到两个客户端并发过渡。覆盖所需异步同步路径、池阈值、VMM 和 IPC 兼容性。
3. 在容器重启、插件滚动更新、Kubelet 重新注册、Pod 删除与同名创建期间，核对租约、账本归属和旧路径不可复用。验证分配结束后关闭对应 Server，插件重启时保留已分配 Server 和账本。由节点管理进程核对运行时身份和回收条件，具体见[租约回收验收](#租约回收验收)。
4. 验证配额缺失、创建挂载失败、长期未启动、进程死亡后仍有 GPU 或 IPC 引用和节点管理进程失联。核对有歧义的租约是否保持隔离。
5. 在目标镜像压力下测量 Hook 的共享锁开销、CUDA 显存池保留量、Server 按需启动延迟和实际节点 DRAM 开销，再确定发布预算和实例保护阈值。
6. 验证 MPS 校准使用实际生效额度，按进程和物理 GPU 去重，将已确认的额外开销纳入配额判断。多个 Context 不重复计量，过期快照无法覆盖同步预扣。核对 10 ms 安全点采样、关键事件刷新，以及接近配额时的待刷新处理。验证 VMM IPC 无法去重时标记校准不可用。 [MPS 校准规则](0_3_2_memory-accounting.md#mps-校准与去重)
7. 验证单进程、MPS 确认有效、无 Managed Memory 且本次 API 限额覆盖已验证时，Hook 仅记账并由 MPS 限额。其他受支持路径执行 Hook 合计检查。

## MPS 连接确认验收

- 模拟客户端列表、Server 归属和限额查询失败、超时或证据不全。验证撤销后下一笔已覆盖的超额申请在调用底层 CUDA 前返回 OOM，额度内申请仍可进入 CUDA。查询恢复后，重新确认当前身份和额度才可恢复仅记账。
- 停止 Manager 刷新，覆盖 35 秒截止时间前、恰好到期和到期后。验证 Hook 心跳不会续期。在 Manager 重启、Server 或客户端 PID 复用、旧响应迟到或账本暂时无法撤销时，验证旧确认也不能超期生效。
- 对同一有效确认分别测试已验证普通分配、MPS 覆盖未知的 API、Managed Memory 和多进程。检查过期或被撤销的校准补记不参与合计，重新确认也不会复活旧样本，已提交用量和在途预扣保持一致。另核对首笔 Managed 请求、分配失败回滚和最后一笔 Managed 归还后的模式恢复。验证客户端额度变为不可验证时，锁内只清除对应进程的补记。运行时能力缺失时执行 Hook 检查。 [限额切换规则](0_3_1_quota-switching.md)

## 租约回收验收

- 验证两个 CUDA 进程首次登记即写心跳，此后各自每 60 秒刷新同一账本中的记录。一个进程停止刷新但容器或 MPS 客户端仍存活时，超时只触发核对，保留 Server 和文件。
- 验证 Informer 只把本节点且 `spec.containers` 申请了配置资源名的 Pod 纳入观察。覆盖资源名覆盖、同名 Pod 重建、同一 Pod 的容器重启，以及插件重启后 Informer 重新同步。确认运行阶段用 Pod UID、容器实例和租约代次关联，分配阶段仍只用设备 ID。
- 验证强制删除 Pod 后旧容器仍在运行时保留租约。覆盖 Pod 已结束但容器从未启动、从未写过心跳的情况，以及心跳尚未超时但节点已确认租约结束的情况。确认仅当旧容器不再使用、Kubelet 不会再用该代次启动容器且 MPS 客户端均已断开时，才关闭对应 Server 并清理 pipe、Hook 配置和账本。

## 进程槽位回收验收

- 在同一容器启动 100 个做普通显存申请、同步、释放并退出的短命 CUDA worker，让首批超过 64 次登记发生在同一个周期核对间隔内。覆盖 Manager 未观察到客户端连接的记录，并保留一个持续持有显存的进程，验证它的槽位和用量不受影响。
- 分别验证正常退出通知、跳过回调的进程退出和槽位满时的按需核对。覆盖同 PID 不同启动时间、容器实例或账本改变、MPS 查询失败和进程证据不全。验证尚有预扣、未完成 GPU 操作、可能保留池内存或跨进程引用的槽位保持原状。
- 模拟全部槽位仍活跃、节点暂时不可用，以及首次访问时账本锁持续被占用。核对登记等待共用一个截止时间、无可用槽位时返回 `CUDA_ERROR_NOT_INITIALIZED`，且没有调用底层分配。 [进程槽位核对与回收](0_2_1_server-lifecycle.md#进程槽位核对与回收)

- 单独覆盖进程目录仍存在但 `status`、`stat`、`cgroup` 或命名空间信息不完整，以及扫描中进程确实退出或 PID 被复用两种结果。确认成功前的在途池或 IPC 操作受保护，确定未建立引用的失败不会留下新的不可回收标记，且不会清除既有标记。模拟 IPC 底层成功后账本写入失败，再分别触发确定失败的 IPC 和池申请，确认它们都无法解除旧的回收保护。另验证登记权限由操作类别决定，并独立于等待预算。
- 在 Jetson 上使用可独立观察开始和结束的 kernel，比较完成同步后退出、未完成时异常退出和 MPS 客户端列表的时间顺序。

## 后续物理显存硬隔离验收

这个阶段单独验收驱动级容器硬上限。需要在真实容器 cgroup 上设置并读回上限，验证同一容器内多个进程的直接 CUDA 和 MPS 分配合计超限时都会被拒绝，并核对未经过 Hook 的分配、显存池保留量和共享 backing 的计量。Managed Memory 单独确认计量边界。 [NVIDIA cgroup 显存分区和限制](https://docs.nvidia.com/deploy/mps/latest/mpsv3-memory-partitioning.html)

## 板上报告

原始证据位于 Jetson 的 `/home/nvidia/shouren/mps-legacy-20261214-4j4EQn/`：

| 报告 | 内容 |
| --- | --- |
| `deploy-env-IHyW6q/report.md`、`dual.IeHARk/report.md`、`dsm.5VpGMj/report.md` | Docker 非特权接入、同 GPU 双 Server 以及物理 SM 放置。 |
| `mem-lifecycle-eFOQt4/report.md`、`agg.d1tTi0/report.md` | 旧版 MPS 限额生效时机及同一 Server 无法汇总两个进程的反例。 |
| `hook.O7U2cW/report.md`、`hook2.64vcqn/report.md` | 无 NVML Hook、进程数切换、进程异常退出和高级 CUDA API。 |
| `trim.WDZkft/report.md` | 默认释放阈值与高阈值下的显存池自动回收对照。 |
| `cal.ZSA2pL/report.md` | 同一 MPS Server 的多进程额度校准、按进程和 GPU 去重、Managed Memory 分项与 VMM IPC 反例。 |
| `periodic.60VQBq/report.md` | 逐次采样开销、周期安全点与事件刷新、同步预扣和旧样本窗口。 |
