# GABS Build Configuration
# This Makefile demonstrates how to build GABS with version information

# Version information
# Use the declared source version for local builds so rebuilt workspace binaries
# keep the release semantic version instead of inheriting a git "-dirty" suffix.
SOURCE_VERSION ?= $(shell sed -n 's/^[[:space:]]*Version = "\([^"]*\)".*/\1/p' internal/version/version.go | head -n 1)
VERSION ?= $(if $(SOURCE_VERSION),$(SOURCE_VERSION),dev)
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# Build flags
LDFLAGS = -ldflags "\
	-X github.com/pardeike/gabs/internal/version.Version=$(VERSION) \
	-X github.com/pardeike/gabs/internal/version.Commit=$(COMMIT) \
	-X github.com/pardeike/gabs/internal/version.BuildDate=$(BUILD_DATE)"

# Default target
.PHONY: all
all: build

# Build the binary
.PHONY: build
build:
	go build $(LDFLAGS) -o gabs ./cmd/gabs

# Build with debug information
.PHONY: build-debug
build-debug:
	go build -gcflags="all=-N -l" $(LDFLAGS) -o gabs ./cmd/gabs

# Run tests
.PHONY: test
test:
	go test -v ./...

# Public docs, example config, and skill must use only neutral game names
# (design/31).
.PHONY: genericity
genericity:
	./scripts/genericity-scan.sh

# Build and check a release candidate with quiet output.
.PHONY: verify
verify:
	@mkdir -p .logs
	@set -e; for step in build test genericity; do \
		log=".logs/verify-$$step.log"; \
		if ! $(MAKE) --no-print-directory "$$step" >"$$log" 2>&1; then \
			printf '%s failed. Full log: %s\n' "$$step" "$$log" >&2; \
			tail -n 40 "$$log" >&2; exit 1; \
		fi; \
	done; printf 'ok\n'

# Build the native Blood acceleration library (optional; Go falls back cleanly)
.PHONY: build-blood
build-blood:
	@mkdir -p build
	@ext=so; case "$$(uname -s 2>/dev/null || echo Windows)" in Darwin) ext=dylib;; MINGW*|MSYS*|CYGWIN*|Windows*) ext=dll;; esac; \
	prefix=lib; if [ "$$ext" = "dll" ]; then prefix=""; fi; \
	cd blood && blood build --release --emit cdylib -o "../build/$${prefix}gabs_blood.$$ext"

# Run Blood unit tests, type-check, and lint
.PHONY: test-blood
test-blood:
	cd blood && blood test && blood check && blood lint

# Clean build artifacts
.PHONY: clean
clean:
	rm -f gabs gabs-test

# Install the binary
.PHONY: install
install:
	go install $(LDFLAGS) ./cmd/gabs

# Show version information that would be embedded
.PHONY: version-info
version-info:
	@echo "Source Version: $(SOURCE_VERSION)"
	@echo "Version: $(VERSION)"
	@echo "Commit: $(COMMIT)"
	@echo "Build Date: $(BUILD_DATE)"

# Build for multiple platforms (example)
.PHONY: build-all
build-all:
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o gabs-linux-amd64 ./cmd/gabs
	GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o gabs-linux-arm64 ./cmd/gabs
	GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o gabs-darwin-amd64 ./cmd/gabs
	GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o gabs-darwin-arm64 ./cmd/gabs
	GOOS=windows GOARCH=amd64 go build $(LDFLAGS) -o gabs-windows-amd64.exe ./cmd/gabs

.PHONY: help
help:
	@echo "Available targets:"
	@echo "  build        - Build the GABS binary with version information"
	@echo "  build-blood  - Build the optional Blood native acceleration library"
	@echo "  test-blood   - Run Blood tests, type-check, and lint"
	@echo "  build-debug  - Build with debug symbols"
	@echo "  test         - Run all tests"
	@echo "  verify       - Build, run tests, and scan public docs with local logs"
	@echo "  clean        - Remove build artifacts"
	@echo "  install      - Install the binary"
	@echo "  version-info - Show version information that would be embedded"
	@echo "  build-all    - Build Windows, macOS, and Linux binaries"
	@echo "  help         - Show this help message"
