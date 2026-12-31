PKG := ./cmd/agent
BIN := ipsupport-code
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64 trinix/amd64 trinix/riscv64

# trinix is built by a Go that knows it (packaging/trinix/README.md): its go
# command. Without one the trinix targets are left out, and said to be.
TRINIX_GO ?=

# Version stamped into the binary: the current tag, else the short commit.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build release archives package test race vet fmt fmtcheck tidy clean

build: ## host binary for local testing
	go build -ldflags "$(LDFLAGS)" -o dist/$(BIN) $(PKG)

release: ## stripped static binaries for every target into dist/
	@mkdir -p dist && rm -f dist/$(BIN)-*   # none of an earlier build goes into the archives
	@for p in $(PLATFORMS); do \
	  set -e; \
	  os=$${p%/*}; arch=$${p#*/}; ext=$$( [ "$$os" = windows ] && echo .exe || echo ); \
	  if [ "$$os" = trinix ]; then \
	    if [ -z "$(TRINIX_GO)" ]; then echo "→ $$os/$$arch left out: no TRINIX_GO"; continue; fi; \
	    echo "→ $$os/$$arch"; \
	    GO="$(TRINIX_GO)" VERSION="$(VERSION)" sh packaging/trinix/build.sh $$arch dist/$(BIN)-$$os-$$arch; \
	    continue; \
	  fi; \
	  echo "→ $$os/$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BIN)-$$os-$$arch$$ext $(PKG); \
	done

archives: release ## build, then package as below
	@$(MAKE) --no-print-directory package VERSION="$(VERSION)"

package: ## package the binaries in dist/ into .tar.gz/.zip + SHA-256 checksums
	@set -e; cd dist; rm -f *.tar.gz *.zip checksums.txt; \
	for f in $(BIN)-*; do \
	  oa=$${f#$(BIN)-}; \
	  case $$f in \
	    *.exe) oa=$${oa%.exe}; cp "$$f" $(BIN).exe; zip -q "$(BIN)_$(VERSION)_$$oa.zip" $(BIN).exe; rm $(BIN).exe ;; \
	    *) cp "$$f" $(BIN); tar -czf "$(BIN)_$(VERSION)_$$oa.tar.gz" $(BIN); rm $(BIN) ;; \
	  esac; \
	done; \
	sha256sum $$(ls | grep -E '^$(BIN)_.*\.(tar\.gz|zip)$$') > checksums.txt; \
	echo "→ archives + checksums.txt in dist/"

test: ## run all tests
	go test ./...

race: ## run all tests with the race detector
	go test -race ./...

vet: ## go vet
	go vet ./...

fmt: ## format the code
	gofmt -w .

fmtcheck: ## fail if anything is unformatted
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then echo "gofmt needed on:"; echo "$$unformatted"; exit 1; fi

tidy: ## tidy modules
	go mod tidy

clean: ## remove build artifacts
	rm -rf dist
