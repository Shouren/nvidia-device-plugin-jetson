# Jetson GPU 显存配额 Helm Chart

适用于 Helm 3、Kubernetes v1.28 和准备好的 Linux arm64 Jetson Orin 节点。一个 release 对应一个节点组和固定的 MiB 预算。不同 release 的节点组选择范围应互斥。

## 节点预检

- 核对 JetPack 6.2、L4T 36.4.3、CUDA 12.6 和旧版 MPS。要求节点上的 CRI 和 PodResources socket 可访问，NVIDIA RuntimeClass 默认名为 `nvidia`。Jetson NVIDIA Runtime 须注入 GPU 设备及匹配的 CUDA 驱动库。Manager 从节点以只读方式取得 `nvidia-cuda-mps-control`、`nvidia-cuda-mps-server`、`/etc/passwd` 和 `/etc/group`。设备及 CUDA 库依赖由 RuntimeClass 提供。Manager 另以只读方式挂载节点设备树的 `/sys/firmware/devicetree/base/compatible` 单个文件，以便在 OCI 屏蔽 `/sys/firmware` 时仍能验证 Tegra 平台。
- Manager 需要 hostPID 和有限的 Linux capabilities，以核对宿主机进程、切换 MPS 用户和访问本地账本。安装命名空间的准入策略须允许相应 hostPath、hostPID 和 capabilities。插件在独立 Pod 内运行，只挂载可写的 Device Plugin 目录和只读的 Manager socket 目录。两个容器都用 UID 0，连接仅对节点 Manager socket 的所有者开放。
- 核对节点上 MPS UID/GID 对应的账号及补充组。当前板上配置为 `1000:1000`、video GID 44、render GID 104。为业务容器配置相同的宿主机身份和节点实际设备组。确认目标节点没有另一套 Manager，也没有其他插件注册同名扩展资源，再打组标签。
- 保留驱动、系统内存和业务余量，选择整数 MiB 预算。Hook 库使用专用父目录。Manager socket、租约、pipe 和日志也须使用专用节点目录，路径与容器运行时看到的宿主机路径一致。

## 参数

| Values | 默认值 | 说明 |
| --- | --- | --- |
| `image.repository` | 必填 | 共用镜像仓库及名称。 |
| `image.tag` | Chart `appVersion` | 使用不可变的发布标签。 |
| `image.pullPolicy` | `IfNotPresent` | 三个容器使用相同的镜像及拉取策略。 |
| `imagePullSecrets` | `[]` | 安装命名空间内的仓库认证 Secret，元素格式为 `{name: registry-secret}`。 |
| `gpumem.capacityMiB` | 必填正整数 | 每个匹配节点的 MiB 预算。 |
| `gpumem.resourceName` | `jetson.nvidia.com/gpumem` | 节点注册的扩展资源名。 |
| `nodeSelector` | `jetson.nvidia.com/gpumem-group: default` | 必须保留非空组名，模板同时固定 Linux 和 arm64。 |
| `tolerations` | `[]` | 两个 DaemonSet 共用。 |
| `resources.plugin`、`resources.manager` | `{}` | 可设置 CPU、内存的 requests 和 limits。Manager 的预算包含 MPS 子进程。 |
| `manager.mpsUID`、`manager.mpsGID` | `1000`、`1000` | MPS 使用的宿主机 UID/GID。 |
| `manager.mpsMaxServers` | `0` | 实例数上限，0 表示无单独上限。 |
| `manager.runtimeClassName` | `nvidia` | Manager 获得 GPU 设备及驱动库的 RuntimeClass。 |
| `paths.devicePluginDir` | `/var/lib/kubelet/device-plugins` | 挂载 Kubelet 插件目录。 |
| `paths.managerDir` | `/run/jetson-gpumem` | 两个 DaemonSet 共享的 Manager socket 目录。 |
| `paths.hookLibrary` | `/opt/jetson-gpumem/libcuda-quota.so` | 节点 Hook 文件的绝对路径，挂载其专用父目录。 |
| `paths.stateDir` | `/var/lib/jetson-mps` | 共享账本和租约状态。 |
| `paths.pipeRoot` | `/run/jetson-mps` | MPS pipe 根目录。路径要为租约代次和 Unix socket 文件名留出长度。 |
| `paths.logRoot` | `/var/log/jetson-mps` | 每个 MPS 实例的日志目录。 |
| `paths.criSocket` | `/run/containerd/containerd.sock` | containerd CRI socket，挂载其目录以观察重建。 |
| `paths.podResourcesSocket` | `/var/lib/kubelet/pod-resources/kubelet.sock` | PodResources socket，挂载其目录。 |
| `paths.mpsControl` | `/usr/bin/nvidia-cuda-mps-control` | 以相同绝对路径挂载到 Manager 的节点控制工具。 |
| `paths.mpsServer` | `/usr/bin/nvidia-cuda-mps-server` | 节点旧版 MPS Server 文件，挂载到 Manager 内的标准工具位置。 |

## 渲染和安装

```sh
helm lint charts/jetson-gpumem --strict \
  --set-string image.repository=registry.example.com/jetson/jetson-gpumem \
  --set gpumem.capacityMiB=4096
helm package charts/jetson-gpumem
```

安装命令见[仓库 README](../../README.md#安装并验证业务-pod)。安装后确认两个 DaemonSet 各在目标节点创建一个 Pod。Manager initContainer 从共用镜像读取 Hook，通过固定的 `/host/hook` 和 `/host/state` 挂载安装到宿主机并检查租约。Manager 主容器继续使用配置的宿主机路径。核对节点资源的 Capacity 和 Allocatable，再用实际的 CUDA Pod 验证分配和释放。

## 升级、回滚与卸载

1. 先核对 Helm 渲染差异。插件使用 RollingUpdate，每次最多一个不可用且没有额外 Pod。仅修改兼容的插件参数时，可独立滚动插件。Manager 使用 OnDelete，旧 Pod 在主动删除或意外重建前继续运行。本 Chart 的三个入口共用同一组镜像配置。
2. 计划内替换 Manager 前，下线并排空该节点的所有业务，持续阻止新业务启动。确认旧容器和 CUDA 客户端已退出，原 Manager 已回收租约与 Server。涉及预算、资源名、节点选择或共享路径的任何变更，或组件版本不兼容时，执行 Helm 变更前必须下线并排空全部受影响节点。
3. 执行 `helm upgrade` 或 `helm rollback`，再逐节点删除需替换的 Manager Pod。核对节点两个主容器和 initContainer 的实际镜像摘要、Hook 内容、socket、租约对账和节点上报数量，使用 CUDA 工作负载验证成功后恢复调度。
4. 卸载前排空全部目标节点并等待原租约回收。执行 `helm uninstall jetson-gpumem -n jetson-system` 后核对 DaemonSet、RBAC 和节点上报。按需移除组标签。Hook、租约状态目录和日志保留在节点上，确认没有引用后由运维处理。

详见 [Spec 中的维护和异常恢复约定](../../docs/spec/0_5_image-and-helm.md#升级与回滚)。

## 常见错误

- **渲染报 image、容量或 path 错误**。设置仓库和正整数 `capacityMiB`，例如 `--set gpumem.capacityMiB=4096`，并确认节点选择及挂载路径符合上表。
- **Manager Hook 安装失败**。检查宿主机目标目录及镜像中的 arm64 Hook。若旧租约仍在且 Hook 内容需要变化，先恢复配套镜像并核对、排空旧租约。
- **找不到 MPS 工具、库或设备**。核对 RuntimeClass、节点工具文件、驱动注入及宿主机 UID/GID。Manager 日志会给出失败的工具或 socket。
- **插件找不到 Manager socket 或分配返回失败**。核对两个 DaemonSet 的节点选择、共享 socket 路径和 Manager 日志。两者启动顺序独立，Manager 恢复后可重新尝试分配。
- **Manager 意外退出**。原 CUDA 客户端可能失去 MPS Server。下线故障节点，核对并结束旧业务及租约后再恢复新的分配。
