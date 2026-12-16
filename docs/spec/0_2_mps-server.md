# 0.2 MPS Server

上级 [0 整体目标](0_goal.md)

## 节点管理与按需启动

节点管理进程收到新的有效 `Allocate` 分配后启动 MPS Server，配置并读回每客户端上限，持有租约及账本的生命周期。对照运行时容器、宿主机 PID、进程启动时间与 Server 客户端列表，记录连接和回收状态。

节点管理进程可以由 systemd 管理，Server 和账本位于宿主机侧并独立于插件 Pod。单节点使用一个管理实例管理同一块 GPU 的租约。插件通过受限的节点本地接口提出租用或释放请求。 [systemd 服务生命周期](https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html) · [Kubernetes v1.28 Device Plugin API](https://github.com/kubernetes/kubernetes/blob/v1.28.0/staging/src/k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1/api.proto)

每个新的容器资源分配使用一套独立的旧版 MPS daemon/server 和一个独立 pipe。启动或重新注册时恢复现有租约，新增实例由资源分配触发。分配回收后关闭对应实例，后续分配创建新的实例。Server 的上限按 CUDA 客户端进程生效。见 [0.1.2 容器分配](0_1_2_container-allocation.md)和 [0.3.1 限额切换](0_3_1_quota-switching.md)。

## Server 配置

| Flag | 含义 |
| --- | --- |
| `--mps-max-servers` | 可选的实例保护阈值，包含创建中、已分配和待回收的 Server。 |
| `--mps-uid`、`--mps-gid` | MPS 的宿主机 UID/GID，当前板上验证使用 `1000:1000`。 |
| `--mps-pipe-root`、`--mps-log-root`、`--state-dir` | 节点本地目录。候选为 `/run/jetson-mps`、`/var/log/jetson-mps` 和 `/var/lib/jetson-mps`。账本随租约存放在节点状态目录下。 |

## 子文档

- [0.2.1 Server 租约、生命周期与回收](0_2_1_server-lifecycle.md)
