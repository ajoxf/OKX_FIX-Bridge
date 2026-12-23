GO ?= go

.PHONY: build test check fmt vet run hubsim loadtest-short bench soak-short image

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

# Short soak against okx-fake (CI: 3 minutes). Long soak: scripts/soak.sh 72h 20
soak-short:
	scripts/soak.sh 3m 20

image:
	docker build -t nexus-fix-bridge:$$(git rev-parse --short HEAD) .
