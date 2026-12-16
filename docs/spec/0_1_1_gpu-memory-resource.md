# 0.1.1 扩展资源与 Quantity

上级 [0.1 Device Plugin](0_1_device-plugin.md)

首版 `jetson.nvidia.com/gpumem` 表达受控容器的应用级 CUDA 显存配额，按已覆盖的 CUDA 分配请求字节数计量。阶段目标见 [0 整体目标](0_goal.md)。

Pod 的 request 和 limit 都是 Kubernetes `resource.Quantity`。扩展资源要求其**数值为整数**，request 和 limit 同时声明时必须相等。Device Plugin 的 `ListAndWatch` 上报设备 ID 列表，Kubelet 以 ID 个数发布容量。协议没有设备权重或单位字段，`Allocate` 只收到本容器的设备 ID。 [Kubernetes 扩展资源](https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/#extended-resources) · [Kubernetes Quantity](https://kubernetes.io/docs/reference/kubernetes-api/definitions/quantity-resource/) · [v1.28 Device Plugin gRPC 定义](https://github.com/kubernetes/kubernetes/blob/v1.28.0/staging/src/k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1/api.proto)

| Pod 的写法 | API 值 | 本设计的处理 |
| --- | ---: | --- |
| `"128"` | 128 | 申请 128 个 ID，对应 128 MiB。 |
| `"128Mi"` | 134217728 | Quantity 语法合法，会请求 134217728 个 ID，超出节点容量。 |
| `"128MiB"` | 无 | `MiB` 是本文使用的单位名，Quantity 的合法二进制后缀为 `Mi`。 |
| `"0.5"` | 0.5 | API Server 拒绝非整数扩展资源。 |

每个设备 ID 代表 1 MiB（1048576 字节）。例如节点预算 4096 MiB，插件报告 `mem-000001` 等共 4096 个稳定 ID。若用户希望继续使用 `128Mi` 形式，可以在上层模板或单独的声明字段中保留该写法，生成 Pod 时再转换为整数。

```yaml
resources:
  requests:
    jetson.nvidia.com/gpumem: "128"
  limits:
    jetson.nvidia.com/gpumem: "128"
```

节点容量界定可参与调度的设备内存预算。Orin 的 CPU 和 iGPU 共用 DRAM，需要按实测为 OS、CPU 工作负载、MPS 进程和驱动开销留出空间。CUDA 上下文和驱动开销也可能减少应用可用于缓冲区的额度。 [CUDA for Tegra 内存架构](https://docs.nvidia.com/cuda/cuda-for-tegra-appnote/#memory-management)

请求如何换算成 Server 和共享账本的额度，见 [0.1.2 Allocate、PreStart 与容器注入](0_1_2_container-allocation.md)。
