# 0 Jetson Orin GPU 显存配额整体目标

状态 **设计草案，待 Review**  
日期 **2026-12-17（北京时间）**

## Spec 目录

- [0.1 Device Plugin](0_1_device-plugin.md)
  - [0.1.1 扩展资源与 Quantity](0_1_1_gpu-memory-resource.md)
  - [0.1.2 Allocate、PreStart 与容器注入](0_1_2_container-allocation.md)
- [0.2 MPS Server](0_2_mps-server.md)
  - [0.2.1 Server 租约、生命周期与回收](0_2_1_server-lifecycle.md)
- [0.3 CUDA Hook](0_3_cuda-hook.md)
  - [0.3.1 MPS 与 Hook 的限额切换](0_3_1_quota-switching.md)
  - [0.3.2 CUDA API 的计量与边界](0_3_2_memory-accounting.md)
- [0.4 验收与实测证据](0_4_validation.md)
- [0.5 镜像构建与 Helm 部署](0_5_image-and-helm.md)

## 首版研发目标与适用范围

**首版交付应用级 CUDA 显存配额。** 在受控镜像内，同一容器的多个 CUDA 进程共享一个配额。首版以受支持的 CUDA 申请字节为同步计量基础，结合可归因、可去重的 MPS 额度消耗进行校准，将已确认的额外开销纳入配额判断。校准存在采样窗口，首版不承诺驱动级物理显存硬隔离。

首版在 Kubernetes v1.28 上为 Jetson Orin 注册 `jetson.nvidia.com/gpumem`，默认一个资源单位对应 1 MiB。每个获配资源的业务容器使用独立的旧版 MPS Server。**MPS 为单个 CUDA 客户端提供已验证的进程级限额，CUDA Hook 为同一容器内的进程维护共享账本，并在受支持的申请路径上执行合计限额。** Hook 通过 `LD_PRELOAD` 注入，无 NVML 依赖。Device Plugin 根据 Kubelet 提供的每个容器资源请求生成分配结果。节点管理进程在新分配到来时创建 Server、Hook 配置、socket 和账本，并保留已提交的资源。节点启动和插件注册阶段只恢复已有分配。

首版支持 Pod 的 `spec.containers` 中申请显存资源的业务容器。`spec.initContainers` 的独立显存配额和租约生命周期不纳入首版目标。

首版按受控镜像和已验证的 CUDA API 划定适用范围。已确认的 Context、kernel 本地内存和显存池保留量按 [MPS 校准与去重规则](0_3_2_memory-accounting.md#mps-校准与去重)补记。跨进程共享 backing 的去重边界及显存池复用可能受限的情况见[显存计量章节](0_3_2_memory-accounting.md)。Jetson 的 CPU 和 iGPU 共用 DRAM，节点配置的可调度预算需给驱动、MPS、框架缓存和主机进程留出余量。

指针分配按实例计量，释放只匹配同地址的活跃实例。异步释放须取得对应 Context 和同步范围的完成证据。CUDA 释放完成后，账本归还失败的实例继续计量并独立重试，不再参与地址匹配。 [分配实例与归还规则](0_3_2_memory-accounting.md#异步释放与地址复用)

当前板卡为 Jetson Orin NX、JetPack 6.2、L4T 36.4.3、CUDA 12.6、旧版 MPS 12060。已实测两套旧版 daemon/server 使用同一块 GPU，两个非特权 Docker 容器可以分别连接各自的 Server。多进程 Hook 验证覆盖直连 CUDA 和旧版 MPS，以及 Driver API 和静态、动态 cudart 的 Runtime API。Kubernetes 端到端接入仍待验证。

## 后续独立目标：物理显存硬隔离

物理显存硬隔离单独立项，并按驱动级容器硬上限验收。首版按应用级配额范围开展研发和验收。后续目标覆盖未经过 Hook 的 CUDA 分配、池实际保留量和共享 backing。当前 Orin 的 cgroup v2 环境没有 `dmem`，NVIDIA `misc` 后端和 hard-limit 接口仍待目标平台验证。具体要求见 [后续物理显存硬隔离验收](0_4_validation.md#后续物理显存硬隔离验收)。 [NVIDIA cgroup 显存分区](https://docs.nvidia.com/deploy/mps/latest/mpsv3-memory-partitioning.html) · [CUDA for Tegra 平台限制](https://docs.nvidia.com/cuda/cuda-for-tegra-appnote/#cuda-features-not-supported-on-tegra)

## 组件分工

首版通过一个 Helm Chart 在每个目标节点部署两个独立 DaemonSet。Device Plugin、Manager 和安装 CUDA Hook 的 initContainer 共用同一个 Linux arm64 镜像。插件可独立滚动更新，Manager 采用 `OnDelete`，计划内维护前由运维下线节点并排空全部业务。[内网构建与代理](0_5_image-and-helm.md#内网构建与代理)由构建端配置。节点准备和安装参数见 [0.5 镜像构建与 Helm 部署](0_5_image-and-helm.md)。

| 组件 | 职责 |
| --- | --- |
| Device Plugin（DaemonSet） | 注册 `gpumem` 并上报健康状态。以每个 `ContainerAllocateRequest` 的设备 ID 为分配输入，按数量计算 MiB，向节点管理进程申请按需创建 Server、Hook 配置和账本。返回该子请求的设备、环境变量和挂载，由 Kubelet 将结果交给对应容器。通过 [Pod Informer](0_1_device-plugin.md#pod-informer) 向节点管理进程提供本节点的 Pod 生命周期信号。 |
| 节点管理进程（Manager DaemonSet） | 为新分配按需启动 MPS Server，配置并读回每客户端上限，管理租约、Hook 配置和账本。容器运行阶段对照 Kubelet、containerd 和 MPS 客户端状态，确认进程归属并处理校准。收到 Pod 生命周期信号或发现 Hook 心跳超时后核对租约，确认租约结束后回收。 |
| CUDA Hook（业务容器内） | 拦截受支持的 CUDA Driver API 及动态入口查询，在共享账本中登记进程、预扣、回滚和归还。Hook 无 NVML 依赖，各 CUDA 进程在同一份容器账本内每 60 秒更新各自的心跳。 |
| containerd/OCI 接入（节点侧） | 在 Kubelet 已应用分配结果后，使用受控 RuntimeClass、运行时元数据和租约代次对账。Pod UID、容器实例及宿主机 PID/cgroup 属于节点运行阶段的信息，分配阶段的输入以 Device Plugin API 提供的设备 ID 为准。 |
| Pod 模板或准入组件 | 为受控镜像配置宿主机 UID/GID、设备组和 RuntimeClass，并校验 Hook 和 MPS 启动配置。 |

## Review 待确认

1. **首版开放范围。** 确认开放应用级 CUDA 配额的节点和受控镜像，并在部署说明中明确 `gpumem` 的配额口径。
2. **业务兼容性。** 确认首版镜像是否依赖 VMM FD 导入导出、未覆盖的异步完成路径或高 release threshold 下长期驻留的池。按实际需求定出兼容清单和显存预算。
3. **节点接入及恢复。** 按 Kubernetes v1.28 和现有 containerd 1.7.27 验证 RuntimeClass、租约标识传递、客户端 PID 映射和节点对账权限。实测后确定按需启动超时、实例保护阈值和心跳超时阈值，验证[租约回收条件](0_2_1_server-lifecycle.md#租约核对与回收)。
4. **未完成 GPU 工作的槽位回收。** Jetson Orin NX 实测中，未完成的 kernel 对应客户端已从 MPS 列表消失，GPU 完成标记仍未出现。MPS 客户端断开只能用于确认连接状态。待评审的方案是在共享账本中标记受支持的 kernel 和 CUDA Graph 提交，按对应 Context 或 Stream 的完成证据解除保护，保留无法确认完成或安全终止的槽位。该保护尚未实现。 [进程槽位回收规则与实测](0_2_1_server-lifecycle.md#进程槽位核对与回收)
5. **节点部署验证。** 在目标 Jetson 上确认 Manager 容器访问旧版 MPS 工具、GPU 设备和宿主机进程所需的挂载与最小权限，验证互斥节点组的预算配置及逐节点升级。详见[部署草案](0_5_image-and-helm.md)。
