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

MATTERBRIDGE_CLIENTS := \
	github.com/matterbridge/matterclient \
	github.com/matterbridge/matrixclient \
	github.com/matterbridge/msteamsclient \
	github.com/matterbridge/rocketchatclient \
	github.com/matterbridge/slackclient \
	github.com/matterbridge/googlechatclient \
	github.com/matterbridge/signalclient \
	github.com/matterbridge/whatsappclient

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
	docker build --build-arg GITHASH=$(GITHASH) -t 42wim/matterircd .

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
profiling-capture: STATS_URL := $(patsubst %/pprof,%/stats,$(PROFILING_URL))
profiling-capture:
	@mkdir -p "$(CAPTURE_DIR)"
	@if [ -x "$(MATTERIRCD_BIN)" ]; then \
		version_out="$$("$(MATTERIRCD_BIN)" --version)" && printf '%s\n' "$$version_out" | tee "$(CAPTURE_DIR)/version.txt"; \
	else \
		echo "warning: $(MATTERIRCD_BIN) not found; skipping version capture" >&2; \
	fi
	@echo "Capturing profiles from $(PROFILING_URL) into $(CAPTURE_DIR)..."
	@curl -fs -o "$(CAPTURE_DIR)/stats1.json" "$(STATS_URL)" || rm -f "$(CAPTURE_DIR)/stats1.json"
	@curl -fs -o "$(CAPTURE_DIR)/heap1.pb.gz" "$(PROFILING_URL)/heap?gc=1"
	@echo "  - CPU profile ($(MATTERIRCD_PROFILING_CPU_SECONDS)s)..."
	@curl -fs -o "$(CAPTURE_DIR)/cpu.pb.gz" "$(PROFILING_URL)/profile?seconds=$(MATTERIRCD_PROFILING_CPU_SECONDS)"
	@curl -fs -o "$(CAPTURE_DIR)/heap2.pb.gz" "$(PROFILING_URL)/heap?gc=1"
	@curl -fs -o "$(CAPTURE_DIR)/stats2.json" "$(STATS_URL)" || rm -f "$(CAPTURE_DIR)/stats2.json"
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

# Expand DEPS entries: short names resolve to github.com/matterbridge/<name>,
# and github.com/matterbridge/* entries without an explicit @ref default to @master.
updatedeps-expand = $(if $(findstring /,$(firstword $(subst @, ,$(1)))),$(1),github.com/matterbridge/$(1))
updatedeps-ref = $(if $(findstring @,$(1)),$(1),$(if $(filter github.com/matterbridge/%,$(1)),$(1)@master,$(1)))
updatedeps-mod = $(firstword $(subst @, ,$(1)))

updatedeps: UPDATEDEPS_PKGS = $(foreach d,$(or $(strip $(DEPS)),$(MATTERBRIDGE_CLIENTS)),$(call updatedeps-ref,$(call updatedeps-expand,$(patsubst %/,%,$(d)))))
updatedeps: UPDATEDEPS_TEST_MODS = $(filter $(MATTERBRIDGE_CLIENTS),$(foreach p,$(UPDATEDEPS_PKGS),$(call updatedeps-mod,$(p))))
updatedeps: UPDATEDEPS_RESTORE_TEST_MODS = $(filter-out $(UPDATEDEPS_TEST_MODS),$(MATTERBRIDGE_CLIENTS))
updatedeps:
	go get $(UPDATEDEPS_PKGS)
	go mod tidy && go mod vendor
	@set -e; \
	for mod in $(UPDATEDEPS_TEST_MODS); do \
		echo "Copying tests for $$mod into vendor/..."; \
		dir="$$(go list -mod=readonly -m -f '{{.Dir}}' "$$mod")"; \
		if [ -z "$$dir" ]; then \
			go mod download "$$mod"; \
			dir="$$(go list -mod=readonly -m -f '{{.Dir}}' "$$mod")"; \
		fi; \
		if [ -z "$$dir" ] || [ ! -d "$$dir" ]; then \
			echo "error: failed to locate module cache directory for $$mod" >&2; \
			exit 1; \
		fi; \
		vdirs="$$(find "vendor/$$mod" -name testdata -prune -o -type d -print)"; \
		printf '%s\n' "$$vdirs" | while IFS= read -r vdir; do \
			[ -n "$$vdir" ] || continue; \
			rel="$${vdir#vendor/$$mod}"; \
			src="$$dir$$rel"; \
			[ -d "$$src" ] || continue; \
			for f in "$$src"/*_test.go; do \
				[ -f "$$f" ] || continue; \
				cp "$$f" "$$vdir/"; \
				chmod u+w "$$vdir/$${f##*/}"; \
			done; \
			if [ -d "$$src/testdata" ]; then \
				rm -rf "$$vdir/testdata"; \
				cp -R "$$src/testdata" "$$vdir/"; \
				chmod -R u+w "$$vdir/testdata"; \
			fi; \
		done; \
	done; \
	for mod in $(UPDATEDEPS_RESTORE_TEST_MODS); do \
		for pat in ":(glob)vendor/$$mod/**/*_test.go" ":(glob)vendor/$$mod/**/testdata/**"; do \
			if [ -n "$$(git ls-files -- "$$pat")" ]; then \
				git archive HEAD -- "$$pat" | tar -x; \
			fi; \
		done; \
	done
	# https://github.com/alecthomas/chroma/pull/1344
	# github.com/sorcix deprecated, restore our own local changes
	git archive HEAD -- \
		vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go \
		vendor/github.com/sorcix/irc/message.go | tar -x
