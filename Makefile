# Ferry build entry points.
#
# All targets assume CGO_ENABLED=0: a static binary is the only way to satisfy
# NFR-OPS-01 (single file, no runtime deps) and to run in a scratch container.

VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILDTIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
MODULE    := github.com/sleep/ferry

LDFLAGS := -s -w \
	-X $(MODULE)/internal/buildinfo.Version=$(VERSION) \
	-X $(MODULE)/internal/buildinfo.Commit=$(COMMIT) \
	-X $(MODULE)/internal/buildinfo.BuildTime=$(BUILDTIME)

GOFLAGS := -trimpath
export CGO_ENABLED = 0

.PHONY: all build test cover lint vet vuln bench release clean install help

all: build

## build: compile all binaries into ./bin
build:
	@mkdir -p bin
	go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/ferry ./cmd/ferry
	@echo "built bin/ferry"

## install: install ferry into GOPATH/bin
install:
	go install $(GOFLAGS) -ldflags "$(LDFLAGS)" ./cmd/ferry

## test: run the suite with the race detector
test:
	go test -race ./...

## test-short: skip tests that build a real binary or touch the network
test-short:
	go test -race -short ./...

## cover: write a coverage profile and print the total
cover:
	go test -race -coverprofile=cover.out -covermode=atomic ./...
	go tool cover -func=cover.out | tail -1

## lint: vet plus gofmt check
lint: vet
	@echo "checking formatting..."
	@test -z "$$(gofmt -l ./cmd ./internal)" || { echo "unformatted files:"; gofmt -l ./cmd ./internal; exit 1; }

## vet: run go vet
vet:
	go vet ./...

## vuln: scan dependencies for known vulnerabilities
vuln:
	govulncheck ./...

## bench: run the benchmarks
bench:
	go test -run '^$$' -bench . -benchmem ./...

## release: cross-compile every shipping target into ./dist
release:
	@mkdir -p dist
	@set -e; for target in \
		darwin/arm64 darwin/amd64 \
		linux/amd64 linux/arm64 \
		windows/amd64 ; do \
		os=$${target%/*}; arch=$${target#*/}; \
		out=dist/ferry-$$os-$$arch; \
		[ "$$os" = "windows" ] && out=$$out.exe; \
		echo "building $$out"; \
		GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $$out ./cmd/ferry; \
	done
	@cd dist && shasum -a 256 * > checksums.txt 2>/dev/null || sha256sum * > checksums.txt
	@ls -lh dist

## clean: remove build artifacts
clean:
	rm -rf bin dist cover.out

## help: list targets
help:
	@grep '^## ' $(MAKEFILE_LIST) | sed 's/^## //' | column -t -s ':'
