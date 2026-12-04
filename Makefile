GO ?= go
GOLANGCI_LINT ?= golangci-lint
LINT_VERSION := v2.15.0
VULN_VERSION := v1.10.0

.PHONY: all build install tools fmt fmt-check tidy-check test vet lint vuln check clean

all: build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o cloud-floating-ip .

install:
	CGO_ENABLED=0 $(GO) install -trimpath .

tools:
	$(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(LINT_VERSION)

fmt:
	$(GO) fmt ./...
	$(GOLANGCI_LINT) fmt ./...

fmt-check:
	@files=$$(gofmt -l .) && { [ -z "$$files" ] || { echo "$$files"; exit 1; }; }

tidy-check:
	$(GO) mod tidy -diff
	$(GO) mod verify

test:
	$(GO) test -race -cover -timeout 3m ./...

vet:
	$(GO) vet ./...

lint:
	$(GOLANGCI_LINT) run ./...

vuln:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(VULN_VERSION) ./...

check: fmt-check tidy-check vet test lint build vuln

clean:
	$(RM) cloud-floating-ip
