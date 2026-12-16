# 0.1.2 Allocate、PreStart 与容器注入

上级 [0.1 Device Plugin](0_1_device-plugin.md)

## 分配与启动核对

首版的容器分配范围见[首版研发目标与适用范围](0_goal.md#首版研发目标与适用范围)。

`ContainerAllocateRequest` 提供 Kubelet 选定的设备 ID，分配时不包含 Pod UID、容器 ID 或宿主机 PID。Device Plugin 按子请求生成对应的 `ContainerAllocateResponse`，Kubelet 负责把结果应用于该容器。租约表示一次资源分配，键使用资源名和规范化设备 ID 集合，分配代次由节点侧维护。 [Kubernetes v1.28 Device Plugin API](https://github.com/kubernetes/kubernetes/blob/v1.28.0/staging/src/k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1/api.proto)

1. **按需创建。** 对每个容器子请求校验设备 ID 的合法性和唯一性，按数量计算 MiB。新的有效分配触发创建一套独立的旧版 MPS daemon/server，等待就绪并写入、读回每客户端限额 `<N>M`。同时生成本次分配的 Hook 配置和上限为 `N × 1048576` 字节的共享账本，使用统一的 aarch64 Hook 库。 [NVIDIA 旧版 MPS 限额](https://docs.nvidia.com/deploy/mps/610/appendix-tools-and-interface-reference.html)
2. **持久化交接。** 返回响应前保存设备 ID 集合、额度、租约代次、Server 标识、pipe、配置、账本路径和响应。同一个正在处理的分配请求共享创建结果，已确认同分配的重试复用对应资源。设备 ID 可在释放后重新分配，旧租约状态有歧义时保留原资源，待节点侧对账后再进行新分配。批量请求失败时回滚本次新建且尚未提交的预留。
3. **按设备 ID 核对。** 启用 `PreStartContainer` 时，仅按设备 ID 核对本地租约、额度、Server 就绪状态和注入文件。核对失败返回明确错误。普通 v1.28 Pod 和 NVIDIA RuntimeClass 为首个验证组合。 [Kubernetes v1.28 Kubelet 设备管理](https://github.com/kubernetes/kubernetes/blob/v1.28.0/pkg/kubelet/cm/devicemanager/manager.go)

## 容器注入

| 注入项 | 设计 |
| --- | --- |
| Jetson GPU 和驱动库 | 使用已验收的 NVIDIA runtime/RuntimeClass。按目标 JetPack 验证 `/dev/nvgpu/igpu0/` 字符设备和驱动库可用性。节点管理进程的 GPU 访问由节点配置提供。 |
| MPS pipe | 将租约的独立 pipe 目录只读挂入容器，用 `CUDA_MPS_PIPE_DIRECTORY` 选择对应 Server。MPS 显存上限由节点设置，无需由业务设置 `CUDA_MPS_PINNED_DEVICE_MEM_LIMIT`。 |
| Hook 和账本 | 只读挂入 aarch64 Hook 库及租约配置。通过 `LD_PRELOAD` 注入库，另挂入按租约隔离的可写共享账本。Hook 复用该账本写入[进程心跳](0_3_cuda-hook.md#共享账本心跳)。环境变量提供账本路径和租约标识的候选形式，目标 CRI 测试需确认注入的实际可见性。 |
| Pod 身份 | 普通 v1.28 Pod 使用默认宿主机 UID 映射。在当前节点设置 `runAsUser: 1000`、`runAsGroup: 1000`，附加组为 `44, 104`。业务容器非特权运行，关闭提权并丢弃 capabilities。 |
| 运行时对账 | Kubelet 应用注入结果后，节点管理进程可使用运行时元数据关联租约与实际容器，用于确认 MPS 客户端归属、校准和回收。此关联在分配完成后验证。OCI `createRuntime` hook 的规范不保证 cgroup 已就绪，最终 cgroup 由目标运行时验证过的阶段读取。检查 MPS pipe 中业务可访问的控制端点。 [OCI hook 时序](https://github.com/opencontainers/runtime-spec/blob/main/config.md#posix-platform-hooks) |

租约保留与回收见 [0.2.1 Server 租约、生命周期与回收](0_2_1_server-lifecycle.md)。容器启动后的限额行为见 [0.3.1 MPS 与 Hook 的限额切换](0_3_1_quota-switching.md)。
