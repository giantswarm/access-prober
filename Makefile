.PHONY: generate build test test-integration lint demo

generate:
	go tool buf generate

build:
	go build -o bin/prober ./cmd/prober
	go build -o bin/driver-direct ./cmd/driver-direct

test:
	go test ./...

test-integration:
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use -p path)" go test -tags integration ./...

lint:
	golangci-lint run

demo:
	hack/demo/run.sh
