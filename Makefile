.PHONY: build test lint

build:
	go build -o bin/warpcode ./cmd/warpcode

test:
	go test -race ./...

lint:
	golangci-lint run ./...
