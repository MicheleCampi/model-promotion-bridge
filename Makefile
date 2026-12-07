# Every target runs what CI runs.
ENVTEST_K8S_VERSION ?= 1.37.0
ENVTEST_DIR ?= $(CURDIR)/bin/envtest

.PHONY: generate verify-generated test vuln build

generate: ## CRD, RBAC and deepcopy from the Go types and their markers
	go tool controller-gen object:headerFile=hack/boilerplate.go.txt paths=./api/...
	go tool controller-gen crd rbac:roleName=manager-role paths=./... output:crd:artifacts:config=config/crd output:rbac:artifacts:config=config/rbac

verify-generated: generate ## fails if the committed files differ from what the markers generate
	@test -z "$$(git status --porcelain -- api config)" || { git status --porcelain -- api config; git diff -- api config; exit 1; }

test: ## unit tests and envtest (a real kube-apiserver and etcd)
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(ENVTEST_DIR) -p path)" \
	  go test -race -count=1 -coverprofile=cover.out ./...

vuln:
	go tool govulncheck ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/manager ./cmd
