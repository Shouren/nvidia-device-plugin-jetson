ARG GO_BUILD_IMAGE=golang:1.22.12-bookworm
ARG HOOK_BUILD_IMAGE=nvidia/cuda:12.6.3-devel-ubuntu22.04
ARG RUNTIME_IMAGE=ubuntu:22.04

FROM --platform=$BUILDPLATFORM ${GO_BUILD_IMAGE} AS go-build
ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY
ARG GOSUMDB
ARG GOPRIVATE
ARG GONOPROXY
ARG GONOSUMDB
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN --mount=type=secret,id=go_netrc,target=/root/.netrc \
    --mount=type=secret,id=build_http_proxy \
    --mount=type=secret,id=build_https_proxy \
    --mount=type=secret,id=build_all_proxy \
    set -eu; \
    if [ -r /run/secrets/build_http_proxy ]; then proxy="$(cat /run/secrets/build_http_proxy)"; export HTTP_PROXY="$proxy" http_proxy="$proxy"; fi; \
    if [ -r /run/secrets/build_https_proxy ]; then proxy="$(cat /run/secrets/build_https_proxy)"; export HTTPS_PROXY="$proxy" https_proxy="$proxy"; fi; \
    if [ -r /run/secrets/build_all_proxy ]; then proxy="$(cat /run/secrets/build_all_proxy)"; export ALL_PROXY="$proxy" all_proxy="$proxy"; fi; \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" go build -trimpath -buildvcs=false -mod=readonly -o /out/jetson-gpumem ./cmd/jetson-gpumem

FROM ${HOOK_BUILD_IMAGE} AS hook-build
WORKDIR /src
COPY hook/ledger.hpp hook/quota.cpp hook/
# Match the production compiler flags used by make hook.
RUN mkdir -p /out && g++ -std=c++17 -O2 -Wall -Wextra -fPIC -shared -pthread \
    -I"${CUDA_HOME:-/usr/local/cuda}/include" hook/quota.cpp -ldl -o /out/libcuda-quota.so

FROM ${RUNTIME_IMAGE}
ARG IMAGE_REVISION=unknown
ARG IMAGE_VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/Project-HAMi/nvidia-jetson-device-plugin" \
      org.opencontainers.image.revision="$IMAGE_REVISION" \
      org.opencontainers.image.version="$IMAGE_VERSION"
COPY --from=go-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=go-build /out/jetson-gpumem /usr/local/bin/jetson-gpumem
COPY --from=hook-build /out/libcuda-quota.so /usr/local/lib/jetson-gpumem/libcuda-quota.so
ENTRYPOINT ["/usr/local/bin/jetson-gpumem"]
CMD ["plugin"]
