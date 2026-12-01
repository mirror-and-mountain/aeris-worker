.PHONY: build test

build:
	go build -o bin/aeris ./cmd/aeris

test:
	go test ./...
