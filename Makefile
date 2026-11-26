.PHONY: generate build test test-integration lint lint-proto demo

generate:
	go tool buf generate

build:
	go build -o bin/prober ./cmd/prober
	go build -o bin/driver-direct ./cmd/driver-direct

test:
	go test ./...

test-integration:
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use -p path)" go test -tags integration ./...

lint: lint-proto
	golangci-lint run

lint-proto:
	go tool buf lint

demo:
	hack/demo/run.sh
