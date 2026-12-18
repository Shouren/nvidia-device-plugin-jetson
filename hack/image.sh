#!/usr/bin/env bash
set -euo pipefail

if [[ -z ${IMAGE:-} || ${IMAGE##*/} != *:* || $IMAGE == *@* || $IMAGE == *: ]]; then
    printf 'Set IMAGE to a repository with an explicit tag.\n' >&2
    exit 1
fi

case ${1:-} in
    push)
        exec docker push "$IMAGE"
        ;;
    build)
        ;;
    *)
        printf 'Expected build or push.\n' >&2
        exit 1
        ;;
esac

build_args=()
for upper in HTTP_PROXY HTTPS_PROXY NO_PROXY ALL_PROXY; do
    case $upper in
        HTTP_PROXY) lower=http_proxy ;;
        HTTPS_PROXY) lower=https_proxy ;;
        NO_PROXY) lower=no_proxy ;;
        ALL_PROXY) lower=all_proxy ;;
    esac
    if [[ ${!upper+x} ]]; then
        value=${!upper}
    elif [[ ${!lower+x} ]]; then
        value=${!lower}
    else
        continue
    fi
    if [[ $value == *://*@* ]]; then
        printf 'Use a BuildKit secret for authenticated %s.\n' "$upper" >&2
        exit 1
    fi
    export "$upper=$value" "$lower=$value"
    build_args+=(--build-arg "$upper" --build-arg "$lower")
done
for key in GOPROXY GOSUMDB GOPRIVATE GONOPROXY GONOSUMDB GO_BUILD_IMAGE HOOK_BUILD_IMAGE RUNTIME_IMAGE; do
    if [[ ${!key+x} ]]; then
        if [[ ${!key} == *://*@* ]]; then
            printf 'Do not put credentials in %s. Use a BuildKit secret or registry authentication.\n' "$key" >&2
            exit 1
        fi
        build_args+=(--build-arg "$key")
    fi
done
for pair in GO_NETRC_FILE:go_netrc BUILD_HTTP_PROXY_FILE:build_http_proxy BUILD_HTTPS_PROXY_FILE:build_https_proxy BUILD_ALL_PROXY_FILE:build_all_proxy; do
    key=${pair%%:*}
    if [[ -n ${!key:-} ]]; then
        build_args+=(--secret "id=${pair#*:},src=${!key}")
    fi
done

exec docker buildx build --platform linux/arm64 --load --tag "$IMAGE" \
    --build-arg "IMAGE_VERSION=${IMAGE##*:}" \
    --build-arg "IMAGE_REVISION=${IMAGE_REVISION:-unknown}" \
    ${build_args[@]+"${build_args[@]}"} .
