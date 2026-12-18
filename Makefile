GO ?= go
CXX ?= g++
CUDA_HOME ?= /usr/local/cuda
OUT ?= bin
IMAGE_REVISION ?= $(shell git rev-parse HEAD 2>/dev/null || printf unknown)
export IMAGE IMAGE_REVISION

# An explicit Make override wins over an inherited alias of the same setting.
define proxy_override
ifeq ($$(origin $(2)),command line)
ifneq ($$(origin $(1)),command line)
override $(1) = $$($(2))
export $(1)
endif
endif
endef
$(eval $(call proxy_override,HTTP_PROXY,http_proxy))
$(eval $(call proxy_override,HTTPS_PROXY,https_proxy))
$(eval $(call proxy_override,NO_PROXY,no_proxy))
$(eval $(call proxy_override,ALL_PROXY,all_proxy))

.PHONY: build hook test test-hook image image-push clean

build:
	mkdir -p "$(OUT)"
	$(GO) build -o "$(OUT)/jetson-gpumem" ./cmd/jetson-gpumem

hook:
	mkdir -p "$(OUT)"
	$(CXX) -std=c++17 -O2 -Wall -Wextra -fPIC -shared -pthread \
		-I"$(CUDA_HOME)/include" hook/quota.cpp -ldl -o "$(OUT)/libcuda-quota.so"

test-hook:
	mkdir -p "$(OUT)"
	$(CXX) -std=c++17 -O2 -Wall -Wextra -pthread -DJETSON_QUOTA_HOOK_TESTING \
		-Ihook/test -Ihook hook/quota_test.cpp -o "$(OUT)/quota-test"
	"$(OUT)/quota-test"

test: test-hook
	$(GO) test -race ./...

image:
	bash hack/image.sh build

image-push:
	bash hack/image.sh push

clean:
	rm -f "$(OUT)/jetson-gpumem" "$(OUT)/libcuda-quota.so" "$(OUT)/quota-test"
