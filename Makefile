GO ?= go

.PHONY: build test test-integration lint run clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o bin/kvmctl ./cmd/kvmctl

test:
	$(GO) test -race ./...

test-integration:
	$(GO) test -tags integration -count=1 -v ./internal/kvm/

lint:
	$(GO) vet ./...
	$(GO) vet -tags integration ./...
	staticcheck ./...

run: build
	./bin/kvmctl

clean:
	rm -rf bin
