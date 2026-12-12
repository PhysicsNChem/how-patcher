# Unified development entrypoint for the hao monorepo.
# Native C/C++/ObjC/Swift targets are declared in release/build/targets.json (release/build/build)
# and runtime/Makefile.

PYTHON ?= python3.14
GO     ?= go
BIN_DIR ?= build/bin

.PHONY: build test ci check-specs boundaries loc help

help:
	@printf "Targets:\n"
	@printf "  make build        Cross-compile Go CLIs (darwin/arm64 + darwin/amd64)\n"
	@printf "  make test         Run Go unit tests with -race (without disk-image tests)\n"
	@printf "  make boundaries   Run Go package dependency boundary checks\n"
	@printf "  make check-specs  Validate all patch specs with Go hao-patch\n"
	@printf "  make loc          Print reproducible LOC breakdown by category and layer\n"
	@printf "  make ci           Run full ci/ci --here\n"

build:
	@mkdir -p "$(BIN_DIR)/arm64" "$(BIN_DIR)/amd64"
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 GOFLAGS=-mod=readonly $(GO) build -trimpath -buildvcs=false -o "$(BIN_DIR)/arm64"/ ./cmd/... ./producers/helpers/shader-cache-worker ./producers/helpers/icon-cache-worker ./producers/helpers/seeds-worker
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 GOFLAGS=-mod=readonly $(GO) build -trimpath -buildvcs=false -o "$(BIN_DIR)/amd64"/ ./cmd/... ./producers/helpers/shader-cache-worker ./producers/helpers/icon-cache-worker ./producers/helpers/seeds-worker
	clang -std=c11 -O2 -Wall -Wextra -arch arm64 -Icryptex/rebuild/worker/lib -o "$(BIN_DIR)/arm64/aot-worker" producers/helpers/aot-worker/main.c cryptex/rebuild/worker/lib/hao_worker.c
	clang -std=c11 -O2 -Wall -Wextra -arch x86_64 -Icryptex/rebuild/worker/lib -o "$(BIN_DIR)/amd64/aot-worker" producers/helpers/aot-worker/main.c cryptex/rebuild/worker/lib/hao_worker.c

# ./ci runs standalone vet for every go.work entry, including on make boundaries.
test:
	@modules=$$($(GO) list -m -f '{{.Path}}/...') && test -n "$$modules" && \
		GOFLAGS=-mod=readonly $(GO) test -race -count=1 $$modules

boundaries:
	GOFLAGS=-mod=readonly $(GO) test -v -count=1 ./ci/...

check-specs:
	CGO_ENABLED=0 GOFLAGS=-mod=readonly $(GO) run ./cmd/hao-patch check-specs --top .

loc:
	$(PYTHON) -I ci/loc.py

ci:
	$(PYTHON) -I ci/ci --here
