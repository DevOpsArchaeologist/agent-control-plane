.PHONY: build test check fmt run

build:
	go build -o bin/agentgw ./cmd/agentgw

test:
	go test -race ./...

check:
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race ./...

fmt:
	gofmt -w .

run: build
	./bin/agentgw -config examples/agentgw.yaml
