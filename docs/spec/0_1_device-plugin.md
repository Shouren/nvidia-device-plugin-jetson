# 0.1 Device Plugin

上级 [0 整体目标](0_goal.md)

## 注册与健康状态

注册 `gpumem` 并上报健康状态。对 `Allocate` 中的每个容器子请求，按设备 ID 数量得到 MiB，向节点管理进程申请创建相应的 Server、Hook 配置和账本。分配输入只包含设备 ID，Kubelet 将设备、环境变量和挂载应用于对应容器。`PreStartContainer` 如启用，也仅依据设备 ID 做本地分配核对。

节点管理进程读取稳定的显存 ID 范围和租约状态，核对存量 Server、socket 及账本。插件建立管理会话，启动 gRPC endpoint，向 Kubelet 注册。空节点完成注册时 Server 数量为零。Kubelet 重启后重新注册，保留原设备 ID 和分配映射。

插件与 Manager 分属独立 DaemonSet。插件重启、兼容升级或回滚不得终止已分配的 Server、重建账本或中断存量 CUDA 客户端。两个 Pod 启动顺序不固定，Manager 不可达时 `Allocate` 和 `PreStartContainer` 不得返回未经核对的成功结果。socket 恢复后应能重新连接，无需重建业务租约。

## Pod Informer

Device Plugin 用 `spec.nodeName` 字段选择器 list/watch 本节点的 Pod，再按 `--resource-name` 筛选在 `spec.containers` 中申请该资源的 Pod。插件的服务账号需要对目标命名空间中的 Pod 具有 `list` 和 `watch` 权限。 [Kubernetes 字段选择器](https://kubernetes.io/docs/concepts/overview/working-with-objects/field-selectors/#list-of-supported-fields)

插件把 Pod UID、命名空间、Pod 名称及终止或删除信号交给节点管理进程，供其触发[租约核对](0_2_1_server-lifecycle.md#租约核对与回收)。Informer 初次同步或重连后的重新列表也用于核对。缓存未同步、watch 中断和临时缺失的记录均视为状态待确认。`Allocate` 和 `PreStartContainer` 仍只依赖设备 ID。

## 资源配置

| Flag | 含义 |
| --- | --- |
| `--resource-name` | 默认 `jetson.nvidia.com/gpumem`，启动时校验扩展资源名。 |
| `--gpumem-capacity-mib` | 节点公布的可调度预算，必填正整数。 |

节点只注册一个显存资源，调度器按 MiB 记账。Server 按需创建可能受节点实际资源、保护阈值和启动超时影响。失败时回滚未提交的预留并报告原因。部署时同一物理 GPU 采用单一分配策略，避免被另一插件同时按独占 GPU 重复调度。

镜像入口、Helm values 与启动参数的对应关系、节点选择和宿主机挂载见[镜像构建与 Helm 部署](0_5_image-and-helm.md)。

## 子文档

- [0.1.1 扩展资源与 Quantity](0_1_1_gpu-memory-resource.md)
- [0.1.2 Allocate、PreStart 与容器注入](0_1_2_container-allocation.md)

Server 的创建与回收见 [0.2 MPS Server](0_2_mps-server.md)。
