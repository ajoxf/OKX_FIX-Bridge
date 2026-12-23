GO ?= go

.PHONY: build test check fmt vet run hubsim loadtest-short bench

build:
	$(GO) build -o bin/ ./cmd/...

test:
	$(GO) test -race -count=1 ./...

fmt:
	gofmt -w .

vet:
	$(GO) vet ./...

check:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	$(GO) vet ./...
	$(GO) test -race -count=1 ./...

run: build
	./bin/nexus-fix-bridge -config configs/bridge.example.json

hubsim: build
	./bin/hub-sim

# Short load tests (CI): static mode, then lease mode with an embedded
# 3-node JetStream cluster. Floors are lenient (shared CI runners); the
# full target is run on production-class hosts (docs/OPERATIONS.md).
loadtest-short:
	$(GO) run ./cmd/loadtest -mode static -orders 3000 -rate 1000 -inflight 500 -min-rate 600
	$(GO) run ./cmd/loadtest -mode lease -orders 2000 -rate 300 -inflight 500 -min-rate 150

bench:
	$(GO) test -run XXX -bench . -benchtime 2s ./internal/journal/
