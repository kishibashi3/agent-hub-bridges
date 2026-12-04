BINARY := github-gateway
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build vet test clean

build:
	go build -ldflags "-X main.version=$(VERSION)" -o $(BINARY) ./cmd/github-gateway

vet:
	go vet ./...

test:
	go test -race ./...

clean:
	rm -f $(BINARY)
