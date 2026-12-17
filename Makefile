GO ?= go
CXX ?= g++
CUDA_HOME ?= /usr/local/cuda
OUT ?= bin

.PHONY: build hook test test-hook clean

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

clean:
	rm -f "$(OUT)/jetson-gpumem" "$(OUT)/libcuda-quota.so" "$(OUT)/quota-test"
