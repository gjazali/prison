HOST_OS := $(shell uname -s)
HOST_MACHINE := $(shell uname -m)
HOST_GOOS ?= $(subst Darwin,darwin,$(subst Linux,linux,$(HOST_OS)))
HOST_GOARCH ?= $(subst aarch64,arm64,$(subst x86_64,amd64,$(HOST_MACHINE)))
GUEST_GOOS ?= linux
GUEST_GOARCH ?= $(HOST_GOARCH)
KERNEL := images/kernel/linux-$(GUEST_GOARCH).gz
ifndef VERSION
VERSION := $(shell date +%Y%m%d-%H%M%S)-dev
endif
LDFLAGS := -s -w -X prison/internal/cli.Version=$(VERSION)

.PHONY: all build guest host kernel test test-guest test-broker test-isolator \
	test-e2e lint install clean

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

host:
	mkdir -p bin
	GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) \
		go build -trimpath -ldflags '$(LDFLAGS)' -o bin/prison ./cmd/prison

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

# test-isolator boots microVMs. It needs Linux with KVM, sudo, and the tools
# that `prison doctor` lists for the aws-firecracker isolator.
test-isolator: build
	go test -tags integration ./internal/isolator/firecracker/... \
		./internal/hostfw/... -run Integration -v

# test-e2e runs the compiled `prison` CLI end-to-end against real micro-VMs,
# broker, host firewall, and ssh-agent (macOS and Linux).
test-e2e: build
	go test -tags e2e -timeout 15m ./e2e/... -v

lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)
	go vet ./...
	@if command -v staticcheck >/dev/null; then staticcheck ./...; fi

install: build
	install -m 0755 bin/prison /usr/local/bin/prison

clean:
	rm -rf bin images/base/prison-guest images/kernel/*.gz \
		images/kernel/version
