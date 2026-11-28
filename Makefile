GO      ?= go
BIN     ?= bin/atom-virt
VERSION ?= $(shell git describe --tags --always 2>/dev/null | sed 's/^v//' || echo 0.1.0)
DIST    ?= dist
LDFLAGS ?= -s -w -X main.version=$(VERSION)

.PHONY: all build build-nocgo test vet fmt run vendor deb bundle clean

all: build

## build: the real thing - KVM through libvirt, needs libvirt-dev and cgo
build:
	CGO_ENABLED=1 $(GO) build -mod=vendor -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/atom-virt

## build-nocgo: no libvirt, runs on the fake backend; useful for the API and UI
build-nocgo:
	CGO_ENABLED=0 $(GO) build -mod=vendor -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/atom-virt

test:
	$(GO) test -mod=vendor ./...

vet:
	$(GO) vet -mod=vendor ./...

fmt:
	gofmt -l -w .

## vendor: bundle dependencies so the build works with no network at all
vendor:
	$(GO) mod vendor
	$(GO) mod verify

## deb: build a Debian package (needs nfpm: go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest)
deb: build
	@command -v nfpm >/dev/null || { echo "nfpm not found: go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2@latest"; exit 1; }
	mkdir -p $(DIST)
	VERSION=$(VERSION) nfpm package -f packaging/nfpm.yaml -p deb -t $(DIST)/

## bundle: a self-contained offline directory with the binary, the package,
## the sources (vendored) and the install script
bundle: deb
	./scripts/build-bundle.sh $(VERSION)

run: build
	./$(BIN) -backend auto -listen 127.0.0.1:8080 -data ./data

clean:
	rm -rf bin $(DIST) tmpdemo
