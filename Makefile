HOST_OS := $(shell uname -s)
HOST_MACHINE := $(shell uname -m)
HOST_GOOS ?= $(subst Darwin,darwin,$(subst Linux,linux,$(HOST_OS)))
HOST_GOARCH ?= $(subst aarch64,arm64,$(subst x86_64,amd64,$(HOST_MACHINE)))
GUEST_GOOS ?= linux
GUEST_GOARCH ?= $(HOST_GOARCH)
KERNEL := images/kernel/linux-$(GUEST_GOARCH).gz
VZ_HELPER := bin/prison-vz
VZ_ENTITLEMENTS := cmd/prison-vz/prison-vz.entitlements
VZ_SOURCES := cmd/prison-vz/Config.swift \
	cmd/prison-vz/Sockets.swift \
	cmd/prison-vz/Proxy.swift \
	cmd/prison-vz/VM.swift \
	cmd/prison-vz/main.swift
SWIFT_FLAGS ?=
ifndef VERSION
VERSION := $(shell date +%Y%m%d-%H%M%S)-dev
endif
LDFLAGS := -s -w -X prison/internal/cli.Version=$(VERSION)
ifdef RELEASE_TAG
LDFLAGS += -X prison/internal/isolator/vz.ReleaseTag=$(RELEASE_TAG)
endif
ifdef KERNEL_SHA256
LDFLAGS += -X prison/internal/isolator/vz.PinnedKernelSHA256=$(KERNEL_SHA256)
endif

.PHONY: all build guest host vz-helper kernel test test-guest \
	test-broker test-isolator test-e2e lint install clean

all: build

build: guest host

guest:
	GOOS=$(GUEST_GOOS) GOARCH=$(GUEST_GOARCH) CGO_ENABLED=0 \
		go build -trimpath -buildvcs=false -ldflags '-s -w' \
		-o images/base/prison-guest ./cmd/prison-guest

# The Linux build embeds the aws-firecracker guest kernel.
ifeq ($(HOST_GOOS),linux)
host: $(KERNEL)
endif

# The macOS build compiles and signs the Virtualization.framework helper, and
# embeds `images/kernel/linux-arm64.gz` whenever present (or after `make kernel`).
ifeq ($(HOST_GOOS),darwin)
host: vz-helper
endif

host:
	mkdir -p bin
	GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) CGO_ENABLED=0 \
		go build -trimpath -buildvcs=false -ldflags '$(LDFLAGS)' \
		-o bin/prison ./cmd/prison

vz-helper: $(VZ_HELPER)

$(VZ_HELPER): $(VZ_SOURCES) $(VZ_ENTITLEMENTS)
	mkdir -p bin
	swiftc -O $(SWIFT_FLAGS) -framework Virtualization -framework Security \
		$(VZ_SOURCES) -o $(VZ_HELPER)
	codesign --force --sign - --entitlements $(VZ_ENTITLEMENTS) $(VZ_HELPER)

$(KERNEL):
	kernel/build.sh images/kernel

kernel:
	kernel/build.sh images/kernel

test:
	go test ./...

test-guest: guest
	go test -tags integration ./internal/guest/... -run Integration -v

test-broker:
	go test -tags integration ./internal/broker/... -run Integration -v

# test-isolator boots microVMs. On Linux it requires KVM, sudo, and the tools
# listed by `prison doctor`.
test-isolator: build
	go test -tags integration ./internal/isolator/... \
		./internal/hostfw/... -run Integration -v

# test-e2e runs the compiled `prison` CLI end-to-end against real micro-VMs,
# broker, and ssh-agent (macOS and Linux).
test-e2e: build
	go test -tags e2e -timeout 15m ./e2e/... -v

lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)
	go vet -tags integration,e2e ./...
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet -tags integration,e2e ./...
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go vet -tags integration,e2e ./...
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go vet -tags integration,e2e ./...
	@if command -v golangci-lint >/dev/null; then \
		golangci-lint run ./...; \
	elif command -v staticcheck >/dev/null; then \
		staticcheck -tags integration,e2e ./...; \
	fi

install: build
	install -m 0755 bin/prison /usr/local/bin/prison
ifeq ($(HOST_GOOS),darwin)
	install -m 0755 $(VZ_HELPER) /usr/local/bin/prison-vz
	codesign --force --sign - --entitlements $(VZ_ENTITLEMENTS) /usr/local/bin/prison-vz
endif

clean:
	rm -rf bin images/base/prison-guest images/kernel/*.gz \
		images/kernel/version
