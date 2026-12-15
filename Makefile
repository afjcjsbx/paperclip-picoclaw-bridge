.PHONY: build test test-race vet fmt docker-build e2e clean

BINARY := bin/paperclip-picoclaw-bridge
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BINARY) ./cmd/paperclip-picoclaw-bridge

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

docker-build:
	docker build -t paperclip-picoclaw-bridge:local .

e2e:
	./e2e/run.sh

clean:
	rm -rf bin
