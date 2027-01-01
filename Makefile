# dejamo Makefile. Run "make" or "make help" for the list of targets.

# The development version, read from cmd/dejamo/main.go.
VERSION := $(shell sed -n 's/^var version = "\(.*\)"$$/\1/p' cmd/dejamo/main.go)

# Pinned tool versions. staticcheck 2026.2.2 is module version v0.8.2.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2

.DEFAULT_GOAL := help

.PHONY: help build test lint e2e dist clean

help: ## List the targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-z0-9-]+:.*## / {printf "  %-8s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build bin/dejamo with the development version
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/dejamo ./cmd/dejamo

test: ## Run the unit tests
	go test ./...

lint: ## Check formatting, run go vet and staticcheck for Linux and macOS
	@out="$$(gofmt -l cmd internal test)"; \
	if [ -n "$$out" ]; then echo "gofmt: these files need formatting:"; echo "$$out"; exit 1; fi
	@# The e2e tag brings in the end-to-end tests, which build only with it.
	GOOS=linux go vet -tags e2e ./...
	GOOS=darwin go vet -tags e2e ./...
	@# Build staticcheck for this machine, then check the code as Linux and
	@# as macOS. "GOOS=linux go run" would build a Linux binary of the tool.
	GOBIN="$(CURDIR)/bin" go install $(STATICCHECK)
	GOOS=linux bin/staticcheck -tags e2e ./...
	GOOS=darwin bin/staticcheck -tags e2e ./...

e2e: build ## Run the end-to-end tests against bin/dejamo
	go test -tags e2e -count=1 ./test/e2e -args -dejamo "$(CURDIR)/bin/dejamo"

dist: ## Build the release binaries into dist/ with the development version
	scripts/release.sh $(VERSION)

clean: ## Remove bin/ and dist/
	rm -rf bin dist
