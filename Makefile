GO ?= go

.PHONY: build test check fmt vet run hubsim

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
	./bin/okx-fix-bridge -config configs/bridge.example.json

hubsim: build
	./bin/hub-sim
