# 0.5 镜像构建与 Helm 部署

上级 [0 整体目标](0_goal.md) · [部署验收](0_4_validation.md#镜像与-helm-部署验收)

**状态：设计草案，待 Review。** 下列文件、命令和配置是拟交付的接口，尚未实现或完成集群验收。

## 交付边界

面向 Kubernetes v1.28、Linux arm64 的 Jetson Orin 节点。一次 Helm 3 安装部署全部项目组件，无需管理员预装 Manager、Hook 或配置 systemd 服务。

| 交付物 | 入口 | 职责 |
| --- | --- | --- |
| 共用镜像 | 根目录 `Dockerfile`、`.dockerignore`、Makefile | 包含 `jetson-gpumem`、`libcuda-quota.so` 和安装逻辑。按启动参数运行插件、Manager 或 Hook 安装程序。 |
| Helm Chart | `charts/jetson-gpumem/` | 提供 `Chart.yaml`、`values.yaml`、`values.schema.json`、模板及说明。管理两个 DaemonSet、各自的 ServiceAccount 和 RBAC。 |

同一 release 的两个 DaemonSet 模板及 Manager 的 initContainer 必须引用完全相同的镜像。Chart 统一解析一次仓库和标签，不提供组件级镜像覆盖。发布标签不可复用，部署时核对实际镜像摘要。

仓库 README 提供从构建到业务 Pod 的最短操作流程，Chart 说明列出全部参数、节点预检、升级回滚和常见错误。共用镜像不作为业务 CUDA 镜像使用。

## 镜像构建与发布

从仓库根目录执行。以下仓库、标签和容量均为示例。

```sh
export IMAGE_REPOSITORY=registry.example.com/jetson/jetson-gpumem
export IMAGE_TAG=dev-$(git rev-parse --short HEAD)
make image IMAGE="$IMAGE_REPOSITORY:$IMAGE_TAG"
make image-push IMAGE="$IMAGE_REPOSITORY:$IMAGE_TAG"
```

- `make image` 使用 Docker Buildx 多阶段构建，目标为 `linux/arm64`，将带指定标签的单平台镜像加载到本地。支持 arm64 原生构建和 amd64 主机构建 arm64 产物。构建工具链和匹配的 CUDA 开发头文件由构建阶段提供，不依赖宿主机 `bin/`、GPU、CUDA SDK 或集群。
- 按 `go.mod`、`go.sum` 编译 `./cmd/jetson-gpumem`，按 `make hook` 的生产配置编译 `hook/quota.cpp`。检查两项产物的 arm64 架构及目标运行环境的动态库兼容性。
- 运行镜像使用 `ENTRYPOINT ["/usr/local/bin/jetson-gpumem"]` 和默认 `CMD ["plugin"]`。Chart 分别传入 `plugin`、`manager`、`install-hook`，其中 `install-hook` 为拟新增的一次性安装入口。
- 限定构建上下文，排除本地配置、凭据、测试输出和开发产物。运行镜像不打包 kubeconfig、编译工具链、CUDA 驱动或 MPS daemon。记录源码 revision 和镜像版本。
- `make image-push` 显式推送指定镜像，沿用构建机的仓库登录配置。普通构建不推送。发布说明记录镜像摘要、Chart 版本、配套 Manager 和 Hook 版本。Chart 可通过 `helm package charts/jetson-gpumem` 独立打包。

## 内网构建与代理

`make image` 和 `make image-push` 的构建步骤接受环境变量和 Make 命令行赋值，同名参数以命令行显式赋值为准。只传入已设置的配置，未配置时保留构建环境与 Go 工具链的默认行为。README 同步提供普通构建、内网构建和认证方式示例。

| 构建配置 | 作用范围 |
| --- | --- |
| `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY`、`ALL_PROXY` | 使用 [Docker 预定义代理参数](https://docs.docker.com/build/building/variables/#proxy-arguments)传给需要联网的构建步骤。支持小写形式，同名大小写冲突时统一采用大写值。 |
| `GOPROXY`、`GOSUMDB` | 仅在 Go 构建阶段生效，覆盖依赖下载和编译。按原值传递代理列表、分隔符和回退策略。禁止自动追加公网源、`direct` 或关闭校验。 |
| `GOPRIVATE`、`GONOPROXY`、`GONOSUMDB` | 按 [Go 模块配置](https://go.dev/ref/mod#private-modules)传递私有模块匹配规则，保留通配符。私有模块也须经内网代理时，显式设置 `GONOPROXY=none`，避免继承 `GOPRIVATE` 后直连源码站。 |
| `GO_BUILD_IMAGE`、`HOOK_BUILD_IMAGE`、`RUNTIME_IMAGE` | 允许分别指定内网仓库中的 Go、CUDA Hook 构建和运行基础镜像。若构建还需安装系统包，须支持使用预装依赖的内网基础镜像或可配置的内部软件源。 |

下例假设内网 Go 代理提供所需依赖并支持校验数据库转发，基础镜像已由构建器的镜像源提供。示例中的主机名须替换为构建容器可访问的地址。

```sh
export HTTP_PROXY=http://proxy.corp.example:3128
export HTTPS_PROXY="$HTTP_PROXY"
export NO_PROXY=localhost,127.0.0.1,goproxy.corp.example,registry.corp.example
export GOPROXY=https://goproxy.corp.example
export GONOPROXY=none
make image IMAGE=registry.corp.example/jetson/jetson-gpumem:dev
```

基础镜像拉取和成品推送由对应的 BuildKit 构建器或 Docker 服务访问仓库。部署者须单独配置这些服务的网络代理、镜像源、受信任 CA 和仓库认证。构建步骤的代理参数不负责这些连接。内网模式仍需能访问依赖源，不承诺完全离线构建。

代理和模块源设置仅用于构建，不写入最终镜像环境、标签或 Helm values。普通参数仅传无凭据的地址。认证代理、私有模块下载凭据等敏感值使用 [BuildKit secret](https://docs.docker.com/build/building/secrets/) 临时挂载，仅在需要的步骤读取。不得写入 Dockerfile 的普通 ARG/ENV、构建日志、镜像层、缓存产物或发布元数据。

## 节点准备

1. 确认节点具备已验收的 JetPack、旧版 MPS、containerd、NVIDIA RuntimeClass 和业务容器所需的设备权限。按[容器注入规则](0_1_2_container-allocation.md#容器注入)准备受控业务镜像。
2. 确认节点可向 Manager 容器提供匹配的旧版 MPS control、server、动态库和 GPU 设备，核对 CRI、PodResources socket 路径及 MPS 用户和设备组。Chart 说明须列出目标板实测的 RuntimeClass、挂载和权限。禁止同时运行另一套管理同一 GPU 的 Manager。
3. 核对 Kubelet 插件目录、现有 GPU 分配策略及系统内存余量，选择正整数 MiB 预算。完成预检后才给节点打上目标组标签。仅凭 arm64 架构不能判定节点已就绪。

## Chart 配置

每个 Helm release 使用一个固定的节点显存预算。不同预算使用不同节点组和 release，节点选择范围不得交叠。首版不自动探测容量，不按百分比换算，也不在运行中热更新。

| values 键 | 默认值或要求 | 用途 |
| --- | --- | --- |
| `image.repository` | 必填，非空 | 镜像仓库和名称，不含标签。 |
| `image.tag` | 默认使用 Chart 的 `appVersion` | 显式标签优先。发布时与构建产物对应。 |
| `image.pullPolicy`、`imagePullSecrets` | `IfNotPresent`、`[]` | 支持私有仓库，引用安装命名空间内已有 Secret。 |
| `gpumem.capacityMiB` | 必填正整数，无默认预算 | 按十进制整数传给 `--gpumem-capacity-mib`，每个匹配节点独立上报该数量。 |
| `gpumem.resourceName` | `jetson.nvidia.com/gpumem` | 对应 `--resource-name`，沿用[资源配置](0_1_device-plugin.md#资源配置)校验规则。 |
| `nodeSelector` | 默认 `jetson.nvidia.com/gpumem-group: default` | 必须包含非空组名，并固定要求 Linux 和 arm64。 |
| `tolerations`、`resources` | `[]`、`{}` | 两个 DaemonSet 共用节点容忍和选择条件。`resources.plugin`、`resources.manager` 分别配置 CPU 和内存，Manager 预算须包含 MPS 子进程。两者均不申请 gpumem。 |
| `paths.devicePluginDir` | `/var/lib/kubelet/device-plugins` | 同目录下的 `kubelet.sock` 和 `jetson-gpumem.sock` 分别传给 `--kubelet-socket`、`--plugin-socket`。 |
| `paths.managerDir` | `/run/jetson-gpumem` | 目录下的 `manager.sock` 传给 `--manager-socket`。 |
| `paths.hookLibrary` | `/opt/jetson-gpumem/libcuda-quota.so` | 传给 `--hook-library`，与 Manager 使用同一宿主机绝对路径。 |
| `manager.mpsUID`、`manager.mpsGID`、`manager.mpsMaxServers` | `1000`、`1000`、`0` | 对应[Server 配置](0_2_mps-server.md#server-配置)，0 表示不设置实例数上限。 |
| `paths.stateDir`、`paths.pipeRoot`、`paths.logRoot` | `/var/lib/jetson-mps`、`/run/jetson-mps`、`/var/log/jetson-mps` | 租约与账本、MPS pipe 和日志目录。 |
| `paths.criSocket`、`paths.podResourcesSocket` | `/run/containerd/containerd.sock`、`/var/lib/kubelet/pod-resources/kubelet.sock` | Manager 运行时对账。 |
| `paths.mpsControl` | `/usr/bin/nvidia-cuda-mps-control` | Manager 容器内可执行的旧版 MPS 控制工具。 |

通过 schema 和模板在渲染阶段拒绝缺失仓库、缺失或非法容量、空节点组及非法路径。容量不接受字符串、`128Mi`、零、负数或小数。路径须为绝对路径，挂载目录不得为根目录。失败信息须指明配置键。

## DaemonSet 与权限

两个 DaemonSet 使用相同的节点选择条件和不同的 Pod 选择器。每个匹配节点各运行一个插件 Pod 和一个 Manager Pod。均通过 Downward API 从 `spec.nodeName` 注入 `NODE_NAME`，使用各自的集群内凭据。ClusterRole 和绑定名区分 release、命名空间和组件。两个 Pod 无启动顺序依赖。

### Device Plugin

- 采用 `RollingUpdate`，设置 `maxUnavailable: 1`、`maxSurge: 0`。按[Pod Informer](0_1_device-plugin.md#pod-informer) 仅授予全命名空间 `pods` 的 `list`、`watch`。
- 可写挂载 Kubelet 插件目录，只读挂载 Manager socket 所在目录以观察 socket 重建。仅将 Hook 的宿主机路径返回给 Kubelet，无需挂载 Hook、账本、CRI 或 PodResources。
- 使用 UID 0 连接 Manager 的 `0600` socket。禁止特权模式和提权，丢弃全部 capabilities，根文件系统只读。不开启 hostPID、hostNetwork。

### Manager

- 采用 `OnDelete`，直接管理每份租约的 MPS daemon/server。仅授予全命名空间 `pods` 的 `get`。使用 hostPID 核对宿主机 PID、启动时间和 cgroup，验证 MPS 客户端 PID 与运行时记录一致。
- 通过专用 hostPath 读写 Manager socket 目录、状态、pipe 和日志目录。项目自有目录由部署流程创建，两个 Pod 共享的目录须支持任一方先启动。节点路径与传给 Kubelet 的路径一致。挂载 CRI、PodResources 所需目录并限制访问范围。不得挂载宿主机根目录。
- 通过节点 NVIDIA 容器环境及必要的只读挂载提供旧版 MPS 工具和依赖。确保 Manager 可按配置切换 UID/GID，MPS 子进程有设备访问权限。工具、Hook 或运行时依赖不可用时报告具体错误，不得确认无效分配。

## Hook 安装

Manager Pod 的 initContainer 从镜像内部独立目录读取 `libcuda-quota.so`，将 `paths.hookLibrary` 的专用父目录作为可写 hostPath 挂载到 `/host/hook`，并使用配置的文件名作为安装目标。账本状态目录挂载到 `/host/state`，两处挂载都与镜像内的 Hook 源路径分开。目标内容相同则直接成功，否则在同一目录写临时文件、校验内容和访问权限后原子重命名。主容器只读挂载 Hook 目录，安装失败不得启动 Manager。业务容器仍按[容器注入规则](0_1_2_container-allocation.md#容器注入)加载。

Manager 和 Hook 成对更新。首次安装使用空节点。意外重建遇到旧租约且需更换 Hook 时，保留旧文件并阻止替换，先恢复配套版本完成对账和排空。

## 安装与运维

下例沿用构建时的环境变量。节点名和 4096 MiB 预算须按现场情况替换。

```sh
kubectl label node jetson-orin jetson.nvidia.com/gpumem-group=default
helm upgrade --install jetson-gpumem ./charts/jetson-gpumem \
  --namespace jetson-system --create-namespace \
  --set-string image.repository="$IMAGE_REPOSITORY" \
  --set-string image.tag="$IMAGE_TAG" \
  --set gpumem.capacityMiB=4096
kubectl -n jetson-system get daemonsets,pods -o wide
kubectl describe node jetson-orin
```

空节点应上报 4096 个资源单位。用已配置的业务 Pod 申请整数 `128` 验证 128 MiB 分配，详见[扩展资源与 Quantity](0_1_1_gpu-memory-resource.md)。

## 节点下线与排空

Manager 的计划内重启、升级、回滚、配置更改、迁移及卸载前，运维必须先将受影响节点下线并排空全部业务。允许保留必要的系统和本项目管理 Pod。维护期间持续阻止新业务启动，包括已绑定 Pod、容器重启及绕过常规调度的工作负载。仅执行 `cordon` 或只检查 GPU Pod 数量不足以证明排空。

确认没有待启动、运行中或终止中的业务 Pod、残留业务容器、CUDA 客户端和在途分配。等待原 Manager 按[租约回收条件](0_2_1_server-lifecycle.md#租约核对与回收)完成清理，确认无遗留租约和 MPS 实例。无法确认时暂停计划内操作。排空由运维流程负责，首版不新增维护模式、状态接口或 Helm 自动排空任务。

## 升级与回滚

1. 升级前检查渲染差异。仅变更兼容的插件参数时可独立滚动。共用镜像变更会同时更新两个模板，插件自动滚动，Manager 旧 Pod 保留至被删除或意外重建。`OnDelete` 无法防止驱逐、节点故障或选择条件变化导致的替换。
2. 逐节点更新要求新旧插件与 Manager 的接口、路径、权限及资源映射兼容。先下线并排空首个维护节点，再执行 `helm upgrade`。逐节点排空后仅删除该节点旧 Manager Pod，由新 Pod 安装配套 Hook。若不兼容，或变更涉及预算、资源名、节点选择及共享路径，先排空所有受影响节点再修改 release。
3. 每个节点核对两个实际镜像摘要、Hook 内容、Manager 对账结果、socket、插件注册和资源数量。确认健康后才恢复业务调度。Helm 操作成功不能代替逐节点核验。
4. 回滚遵循相同排空与兼容要求。执行 `helm rollback` 后逐节点替换需要回退的 Manager Pod，核实 Hook 同步恢复。

## 卸载

先排空整个 release 的目标节点并确认租约回收完成，再执行 `helm uninstall jetson-gpumem -n jetson-system`。检查资源撤销和手工标签。Chart 不递归删除宿主机 Hook、状态或日志目录，残留文件由运维确认无引用后处理。
