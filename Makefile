# SPDX-License-Identifier: Apache-2.0
SHELL := /bin/bash
BINARY := rayflock
VERSION ?= v0.1.0-rc1
LDFLAGS := -s -w -X github.com/BaiTian6641/RayFlock/cmd/rayflock/version.Version=$(VERSION)
BLENDER ?= /Applications/Blender.app/Contents/MacOS/Blender

.PHONY: all build test test-race lint vuln web extension release clean license-check

all: build

build:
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
	@echo "Checking GPL-3.0 import bpy boundary..."
	@if grep -rn --include="*.py" -E '^\s*(import\s+bpy|from\s+bpy\b)' . --exclude-dir=blender --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=.worktrees; then \
		echo "ERROR: import bpy found outside blender/ directory!"; exit 1; \
	else \
		echo "OK: All bpy imports reside strictly inside blender/"; \
	fi

web:
	cd web && npm ci && npm run build

extension:
	mkdir -p dist
	"$(BLENDER)" --command extension validate blender/extension
	"$(BLENDER)" --command extension build --source-dir blender/extension --output-filepath dist/rayflock_blender_extension.zip

release: web extension
	mkdir -p dist
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_arm64 ./cmd/rayflock
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_arm64 ./cmd/rayflock
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_windows_amd64.exe ./cmd/rayflock
	cd dist && shasum -a 256 $(BINARY)_* rayflock_blender_extension.zip > SHA256SUMS

clean:
	rm -rf bin dist
