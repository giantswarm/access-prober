##@ access-prober

.PHONY: generate build-binaries test-integration lint-proto demo demo-teleport

generate: ## Generates the driver contract code with buf, with imports grouped as the lint check expects.
	go tool buf generate
	goimports -local github.com/giantswarm/access-prober -w gen/

build-binaries: ## Builds the prober and both drivers into bin/.
	go build -o bin/prober ./cmd/prober
	go build -o bin/driver-direct ./cmd/driver-direct
	go build -o bin/driver-teleport ./cmd/driver-teleport

test-integration: ## Runs the tests that need a Kubernetes API (envtest), including the end-to-end loop.
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use -p path)" go test -tags integration ./...

lint-custom: lint-proto

lint-proto: ## Lints the driver contract with buf.
	go tool buf lint

demo: ## Runs a kind cluster with driver-direct and the prober.
	hack/demo/run.sh

demo-teleport: ## Runs driver-teleport and the prober against the test Teleport cluster.
	hack/teleport-dev/run.sh
