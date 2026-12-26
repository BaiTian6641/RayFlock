# SPDX-License-Identifier: Apache-2.0
SHELL := /bin/bash
BINARY := rayflock
VERSION ?= v0.1.0-rc1
LDFLAGS := -s -w -X github.com/BaiTian6641/RayFlock/cmd/rayflock/version.Version=$(VERSION)
BLENDER ?= /Applications/Blender.app/Contents/MacOS/Blender

.PHONY: all build test test-race lint vuln web check-web extension runtime release clean license-check

all: build

build: check-web
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/rayflock

test:
	go test ./...

test-race:
	go test -race -count=1 ./...

lint:
	golangci-lint run ./...

vuln:
	govulncheck ./...

license-check:
	python3 deploy/check_licenses.py

# Verify the exact Vite entrypoints, including stale index.html after a clean checkout.
check-web:
	@if ! test -d web/dist/assets || ! test -s web/dist/index.html; then $(MAKE) web; fi
	@set -e; for ext in js css; do \
		asset=$$(grep -Eo "/assets/[^\"]+\.$$ext" web/dist/index.html | head -1); \
		test -n "$$asset" && test -s "web/dist$$asset" || { echo "Missing SPA $$ext asset. Run make web." >&2; exit 1; }; \
	done

web:
	cd web && npm ci && npm run build

runtime:
	python3 deploy/package_runtime.py

extension:
	mkdir -p dist
	"$(BLENDER)" --command extension validate blender/extension
	"$(BLENDER)" --command extension build --source-dir blender/extension --output-filepath dist/rayflock_blender_extension.zip

release: web extension runtime license-check
	mkdir -p dist
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_arm64 ./cmd/rayflock
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_arm64 ./cmd/rayflock
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_windows_amd64.exe ./cmd/rayflock
	cd dist && shasum -a 256 rayflock_darwin_* rayflock_linux_* rayflock_windows_* rayflock_blender_extension.zip rayflock_blender_runtime.tar.gz rayflock_blender_runtime.zip > SHA256SUMS

clean:
	rm -rf bin dist
