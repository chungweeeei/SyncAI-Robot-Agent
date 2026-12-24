.PHONY: build run test test-race fmt vet tidy

build:
	go build -o bin/app ./cmd

run:
	go run ./cmd -config config/dog.json

test:
	go test ./...

test-race:
	go test -race ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

tidy:
	go mod tidy
