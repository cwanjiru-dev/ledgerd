GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
FUZZTIME  ?= 30s

.PHONY: all build test race cover vet fmt fmt-check lint fuzz tidy run clean ci

all: ci

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/ledgerd ./cmd/ledgerd

test:
	$(GO) test ./...

race:
	$(GO) test -race -count=1 -shuffle=on ./...

cover:
	$(GO) test -race -coverprofile=coverage.out -covermode=atomic ./...
	$(GO) tool cover -func=coverage.out | tail -1

vet:
	$(GO) vet ./...

fmt:
	gofmt -s -w .

fmt-check:
	@test -z "$$(gofmt -s -l .)" || (echo "run 'make fmt':"; gofmt -s -l .; exit 1)

lint:
	golangci-lint run ./...

# go test -fuzz runs one target per invocation.
fuzz:
	$(GO) test -run='^$$' -fuzz='^FuzzParse$$'                 -fuzztime=$(FUZZTIME) ./internal/money
	$(GO) test -run='^$$' -fuzz='^FuzzParseFormatRoundTrip$$'  -fuzztime=$(FUZZTIME) ./internal/money
	$(GO) test -run='^$$' -fuzz='^FuzzOpen$$'                  -fuzztime=$(FUZZTIME) ./internal/wal
	$(GO) test -run='^$$' -fuzz='^FuzzParseCSV$$'              -fuzztime=$(FUZZTIME) ./internal/reconcile

tidy:
	$(GO) mod tidy

run: build
	./bin/ledgerd -addr 127.0.0.1:8080 -data-dir ./data

clean:
	rm -rf bin coverage.out

# Everything CI checks except golangci-lint and fuzzing.
ci: fmt-check vet build race
