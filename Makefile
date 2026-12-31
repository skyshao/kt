REV := $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.gitRev=$(REV)

.PHONY: build build-all vet test verify clean

vet:
	go vet -buildvcs=false ./...

test:
	go test -p 1 -count=1 -buildvcs=false ./...

verify: vet test

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o bin/kt ./cmd/kt

build-all:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o dist/kt-linux-amd64 ./cmd/kt
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o dist/kt-linux-arm64 ./cmd/kt

clean:
	rm -rf dist bin/kt bin/kt-* bin/kt.exe
