# Jetson GPU 显存 Device Plugin

这个开发版本面向 Jetson Orin 上受控的 Kubernetes CUDA 工作负载。资源默认注册为 `jetson.nvidia.com/gpumem`，每个整数单位对应 1 MiB。应用级配额、CUDA API 覆盖范围和验收要求见 [Spec](docs/spec/0_goal.md)。

## 构建

Go 组件使用 Kubernetes v1.28 的 API。CUDA Hook 在具备 CUDA 开发头文件的 Linux arm64 环境中构建。

```sh
make build
make hook CUDA_HOME=/usr/local/cuda
make test
```

## 进程和权限

- `jetson-gpumem manager` 在宿主机运行，持有 MPS Server、管道、共享账本及持久化租约。为它提供节点名、能读取 Pod 的 kubeconfig，以及目标节点的 containerd CRI 和 Kubelet PodResources socket。管理 socket 默认仅其所有者可访问。
- `jetson-gpumem plugin` 注册到 Kubelet 并观察本节点的 Pod。为它提供同一个节点名与管理 socket，以及能 list/watch 工作负载 Pod 的凭据。在 Pod 内运行时可使用其 ServiceAccount。配置 `--gpumem-capacity-mib` 为经实测留出系统余量后的整数预算。
- `--hook-library` 在两个进程中指向同一个宿主机绝对路径。目标工作负载通过 NVIDIA RuntimeClass 获得设备和驱动库，其 UID/GID 及补充组按节点环境配置。节点管理进程和插件各自的 flags 可通过子命令的 `--help` 查看。

## 当前验证范围

本机测试涵盖租约持久化、批量失败回滚和 Pod 身份核对。未证明结束的租约保持隔离。已经确认进程退出并断开 MPS，且其账本没有未释放申请的进程记录可以回收。仍有账本余额或引用状态不明的异常退出保守保留，等待租约结束。完整的 Orin Kubernetes 端到端验收和 CUDA 高级路径见[验收计划](docs/spec/0_4_validation.md)。
