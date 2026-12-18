# Jetson GPU 显存 Device Plugin

面向 Jetson Orin 上受控的 Kubernetes CUDA 工作负载。默认资源名为 `jetson.nvidia.com/gpumem`，每个整数单位对应 1 MiB。支持的 CUDA 路径和配额语义见 [Spec](docs/spec/0_goal.md)。

## 构建镜像

```sh
export IMAGE_REPOSITORY=registry.example.com/jetson/jetson-gpumem
export IMAGE_TAG=dev-$(git rev-parse --short HEAD)
make image IMAGE="$IMAGE_REPOSITORY:$IMAGE_TAG"
make image-push IMAGE="$IMAGE_REPOSITORY:$IMAGE_TAG"
```

多阶段构建以 Linux arm64 为目标，将镜像加载到本地。从 amd64 运行时，Buildx 构建器须能执行 arm64 的 CUDA 编译阶段，例如使用 arm64 构建节点或已配置的模拟支持。显式推送前通过 Docker 的登录配置向目标仓库认证。发布记录保存镜像摘要、Chart 版本、源码 revision 及配套 Manager 和 Hook 版本。使用唯一标签，升级时核对两个 DaemonSet 和安装容器的实际镜像摘要。

内网构建可传入 `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY`、`ALL_PROXY` 和 Go 模块参数，或指定内网的 `GO_BUILD_IMAGE`、`HOOK_BUILD_IMAGE`、`RUNTIME_IMAGE`。

```sh
export HTTPS_PROXY=http://proxy.corp.example:3128
export NO_PROXY=localhost,127.0.0.1,goproxy.corp.example,registry.corp.example
GOPROXY=https://goproxy.corp.example GONOPROXY=none \
  make image IMAGE="$IMAGE_REPOSITORY:$IMAGE_TAG"
```

认证代理使用 `BUILD_HTTP_PROXY_FILE`、`BUILD_HTTPS_PROXY_FILE` 或 `BUILD_ALL_PROXY_FILE` 指定含完整地址的文件。私有 Go 模块可用 `GO_NETRC_FILE` 指定 netrc 文件。构建使用 BuildKit secret 挂载这些文件。仓库拉取与推送的代理、CA 和认证由 Docker 服务或 BuildKit 构建器配置。详见[内网构建与代理](docs/spec/0_5_image-and-helm.md#内网构建与代理)。

## 安装并验证业务 Pod

先按 [Chart 节点预检](charts/jetson-gpumem/README.md#节点预检)核对 JetPack、RuntimeClass 和节点预算，再标记节点。示例使用 4096 MiB，请替换为实测预算。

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

使用受控的 CUDA **业务镜像**运行实际 CUDA 命令。将下面的示例保存为 `pod.yaml`，替换成已有 CUDA 入口的业务镜像。Pod 申请 128 MiB，示例设备组来自当前 Jetson 基线。

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: jetson-quota-smoke
spec:
  restartPolicy: Never
  runtimeClassName: nvidia
  securityContext:
    runAsUser: 1000
    runAsGroup: 1000
    supplementalGroups: [44, 104]
  containers:
    - name: cuda
      image: registry.example.com/workloads/jetson-cuda:version
      resources:
        requests:
          jetson.nvidia.com/gpumem: 128
        limits:
          jetson.nvidia.com/gpumem: 128
```

```sh
kubectl apply -f pod.yaml
kubectl logs jetson-quota-smoke
```

升级、回滚和卸载前按 [Chart 运维说明](charts/jetson-gpumem/README.md#升级回滚与卸载)下线并排空受影响节点。
