GITHASH := $(shell git describe --always --exclude '*')
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

ifeq ($(GOOS),linux)
ifneq (,$(filter $(GOARCH),amd64 arm64))
CGO_ENABLED ?= 1
endif
endif

MATTERIRCD_BIN ?= ./matterircd
MATTERIRCD_PROFILING_URL ?= http://localhost:6060/debug/pprof
MATTERIRCD_PROFILING_CPU_SECONDS ?= 60
MATTERIRCD_PROFILING_TRACE_SECONDS ?= 10

# Direct bypassing caches to ensure we don't get stale or out-of-date versions
export GOPROXY=direct

.PHONY: build build-noai build-signal clean docker libsignal lint lint-signal profiling profiling-capture release updatedeps

build:
	CGO_ENABLED=$(or $(CGO_ENABLED),0) go build -tags goolm -ldflags="-s -w -X main.githash=$(GITHASH)"
	@echo $(GITHASH)

build-noai:
	CGO_ENABLED=$(or $(CGO_ENABLED),0) go build -tags "goolm noai" -ldflags="-s -w -X main.githash=$(GITHASH)"
	@echo $(GITHASH)

libsignal:
	RUSTFLAGS="$${RUSTFLAGS--C target-cpu=native}" sh vendor/github.com/matterbridge/signalclient/build-libsignal.sh build

build-signal:
	LIBRARY_PATH="$$(sh vendor/github.com/matterbridge/signalclient/build-libsignal.sh path)" \
		CGO_ENABLED=1 go build -tags "goolm,signal" -ldflags="-s -w -X main.githash=$(GITHASH)"
	@echo $(GITHASH)

lint-signal:
	LIBRARY_PATH="$$(sh vendor/github.com/matterbridge/signalclient/build-libsignal.sh path)" \
		CGO_ENABLED=1 golangci-lint run --build-tags goolm,signal
	LIBRARY_PATH="$$(sh vendor/github.com/matterbridge/signalclient/build-libsignal.sh path)" \
		CGO_ENABLED=1 golangci-lint run --build-tags goolm,signal vendor/github.com/matterbridge/signalclient/

clean:
	rm -rf dist/

docker:
	docker build -t 42wim/matterircd .

lint:
	golangci-lint run
	golangci-lint run vendor/github.com/matterbridge/matterclient/
	golangci-lint run vendor/github.com/matterbridge/matrixclient/
	golangci-lint run vendor/github.com/matterbridge/msteamsclient/
	golangci-lint run vendor/github.com/matterbridge/rocketchatclient/
	golangci-lint run vendor/github.com/matterbridge/slackclient/
	golangci-lint run vendor/github.com/matterbridge/googlechatclient/
	golangci-lint run vendor/github.com/matterbridge/signalclient/
	golangci-lint run vendor/github.com/matterbridge/whatsappclient/

profiling: TMP_HEAP_FILE := $(shell mktemp /tmp/matterircd-heap.XXXXXX.pb.gz)
profiling:
	@ps -o user,pid,pcpu,%mem,vsize,rss,stat,bsdtime,cmd,lstart -C matterircd
	@echo

	@echo -n "goroutines: "
	@curl -fs "$(MATTERIRCD_PROFILING_URL)/goroutine?debug=2"  | grep -c '^goroutine'
	@echo

	@curl -fs "$(MATTERIRCD_PROFILING_URL)/heap?gc=1" > "$(TMP_HEAP_FILE)"
	@go tool pprof -alloc_space -top -cum -unit mb "$(TMP_HEAP_FILE)" | grep -v '^[[:space:]]*0[[:space:]]*' | head -n 24
	@echo
	@go tool pprof -inuse_space -top -cum -unit kb "$(TMP_HEAP_FILE)" | grep -v '^[[:space:]]*0[[:space:]]*' | grep -Ev '(^(File: |Build ID: |Time: )|(%[[:space:]]+5[0-4][0-9](\.[0-9][0-9])?kB ))' | head -n 24
	@rm -f "$(TMP_HEAP_FILE)"

profiling-capture: CAPTURE_DIR := $(or $(MATTERIRCD_PROFILING_DIR),/tmp/matterircd-pprof-$(shell date +%Y%m%d-%H%M%S))
profiling-capture: PROFILING_URL := $(patsubst %/,%,$(MATTERIRCD_PROFILING_URL))
profiling-capture:
	@mkdir -p "$(CAPTURE_DIR)"
	@if [ -x "$(MATTERIRCD_BIN)" ]; then \
		version_out="$$("$(MATTERIRCD_BIN)" --version)" && printf '%s\n' "$$version_out" | tee "$(CAPTURE_DIR)/version.txt"; \
	else \
		echo "warning: $(MATTERIRCD_BIN) not found; skipping version capture" >&2; \
	fi
	@echo "Capturing profiles from $(PROFILING_URL) into $(CAPTURE_DIR)..."
	@curl -fs -o "$(CAPTURE_DIR)/heap1.pb.gz" "$(PROFILING_URL)/heap?gc=1"
	@echo "  - CPU profile ($(MATTERIRCD_PROFILING_CPU_SECONDS)s)..."
	@curl -fs -o "$(CAPTURE_DIR)/cpu.pb.gz" "$(PROFILING_URL)/profile?seconds=$(MATTERIRCD_PROFILING_CPU_SECONDS)"
	@curl -fs -o "$(CAPTURE_DIR)/heap2.pb.gz" "$(PROFILING_URL)/heap?gc=1"
	@echo "  - Execution trace ($(MATTERIRCD_PROFILING_TRACE_SECONDS)s)..."
	@curl -fs -o "$(CAPTURE_DIR)/trace.out" "$(PROFILING_URL)/trace?seconds=$(MATTERIRCD_PROFILING_TRACE_SECONDS)"
	@curl -fs -o "$(CAPTURE_DIR)/mutex.pb.gz" "$(PROFILING_URL)/mutex"
	@curl -fs -o "$(CAPTURE_DIR)/block.pb.gz" "$(PROFILING_URL)/block"
	@curl -fs -o "$(CAPTURE_DIR)/goroutines.txt" "$(PROFILING_URL)/goroutine?debug=1"
	@echo "Done: $(CAPTURE_DIR)"

release: PARALLELISM := $(shell OMP_THREAD_LIMIT=8 nproc 2>/dev/null || echo 1)
release:
	goreleaser release --skip publish --parallelism $(PARALLELISM)
	cd dist && set -e; \
	for i in $$(awk '{ print $$2 }' checksums.txt); do \
		dist_arch=$$(echo $$i | awk -F- '{ print $$(NF-1) "-" $$NF }' | sed -e 's/-/_/g' -e 's/.exe//g' -e 's/armv6/arm_6/g'); \
		mv matterircd*_$${dist_arch}*/matterircd* $$i; \
	done; \
	rm -f artifacts.json config.yaml

updatedeps:
	go get \
		github.com/matterbridge/matterclient@master \
		github.com/matterbridge/matrixclient@master \
		github.com/matterbridge/msteamsclient@master \
		github.com/matterbridge/rocketchatclient@master \
		github.com/matterbridge/slackclient@master \
		github.com/matterbridge/googlechatclient@master \
		github.com/matterbridge/signalclient@master \
		github.com/matterbridge/whatsappclient@master
	go mod tidy && go mod vendor
	# https://github.com/alecthomas/chroma/pull/1344
	git checkout -q vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go
	# github.com/sorcix deprecated, restore our own local changes
	@rm -f vendor/github.com/sorcix/irc/message.go
	git checkout -q vendor/github.com/sorcix/irc/message.go
