.PHONY: build test lint

BIN := bin/warpcode$(shell go env GOEXE)

build:
	go build -o $(BIN) ./cmd/warpcode

test:
	go test -race ./...

lint:
	golangci-lint run ./...
