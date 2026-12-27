# SPDX-License-Identifier: Apache-2.0
SHELL := /bin/bash
BINARY := rayflock
VERSION ?= v0.1.0-rc1
LDFLAGS := -s -w -X github.com/BaiTian6641/RayFlock/cmd/rayflock/version.Version=$(VERSION)
BLENDER ?= /Applications/Blender.app/Contents/MacOS/Blender
GOLDEN_GATES ?= 4a,4b,4c,4d

.PHONY: all build test test-race test-pure lint vuln web check-web web-qa extension runtime desktop-macos desktop-windows release clean license-check ci-blender blender-integration blender-smoke qualify

all: build

build: check-web
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/rayflock

test:
	go test ./...

test-race:
	go test -race -count=1 ./...

test-pure:
	CGO_ENABLED=0 go test -count=1 ./...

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

web-qa:
	cd web && npm ci && npx tsc --noEmit && npm test && npm run build
	node --test web/e2e/monitor.e2e.mjs

runtime:
	python3 deploy/package_runtime.py

desktop-macos:
	./desktop/macos/build_macos_apps.sh

desktop-windows:
	mkdir -p dist
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-H=windowsgui -s -w" -o dist/RayFlock-Controller-win64.exe ./cmd/rayflock-controller-win
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-H=windowsgui -s -w" -o dist/RayFlock-Worker-win64.exe ./cmd/rayflock-worker-win

# GitHub's Linux runners cache only the archive. Check it against the official
# release checksums on each use, including restores in the publishing job.
ci-blender:
	@test -n "$$RUNNER_TEMP"
	sudo apt-get update
	sudo apt-get install -y --no-install-recommends xz-utils libvulkan1 libgl1 libegl1 libxi6 libxrender1 libxxf86vm1 libxfixes3 libxkbcommon0 libsm6 libice6 libdbus-1-3 libgomp1 libtbb12
	@set -euo pipefail; \
		mkdir -p "$$RUNNER_TEMP/blender-download" "$$RUNNER_TEMP/blender"; \
		cd "$$RUNNER_TEMP/blender-download"; \
		base=https://download.blender.org/release/Blender5.3; \
		archive=blender-5.3.1-linux-x64.tar.xz; \
		if ! test -s "$$archive"; then curl -fsSL --retry 4 "$$base/$$archive" -o "$$archive"; fi; \
		curl -fsSL --retry 4 "$$base/blender-5.3.1.sha256" | \
			awk -v file="$$archive" '$$2 == file || $$2 == "*" file {print $$1 "  " file}' | sha256sum -c -; \
		tar -xJf "$$archive" --strip-components=1 -C "$$RUNNER_TEMP/blender"; \
		"$$RUNNER_TEMP/blender/blender" --version

extension:
	mkdir -p dist
	rm -f dist/rayflock_blender_extension.zip
	"$(BLENDER)" --command extension validate blender/extension
	"$(BLENDER)" --command extension build --source-dir blender/extension --output-filepath dist/rayflock_blender_extension.zip
	test -s dist/rayflock_blender_extension.zip

# Also require an explicit PASS so a skipped or renamed smoke cannot go green.
blender-smoke:
	@test -x "$(BLENDER)"
	@set -o pipefail; \
		PATH="$$(dirname "$(BLENDER)"):$$PATH" BLENDER_EXE="$(BLENDER)" RAYFLOCK_REQUIRE_BLENDER=1 \
		go test -race -count=1 -run TestBlenderWarmSessionSmoke ./internal/worker -v | \
		awk '{print} /^--- PASS: TestBlenderWarmSessionSmoke / {passed=1} END {exit !passed}'

blender-integration: export BLENDER_EXE := $(BLENDER)
blender-integration: extension blender-smoke
	RAYFLOCK_REQUIRE_BLENDER=1 BLENDER_EXE="$(BLENDER)" go test -race -count=1 ./tests/security
	python3 blender/tests/test_stream_e.py
	python3 blender/asset_tracer/test_tracer.py
	python3 blender/live_session/test_warm_worker.py
	"$(BLENDER)" --background --factory-startup --disable-autoexec --python-exit-code 1 -P blender/extension/tests/test_extension.py
	python3 tests/golden/run_golden.py --blender "$(BLENDER)" --device CPU --gates "$(GOLDEN_GATES)"

qualify: license-check web-qa
	$(MAKE) test-race test-pure lint vuln blender-integration

release: qualify runtime
	mkdir -p dist
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_arm64 ./cmd/rayflock
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_darwin_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_amd64 ./cmd/rayflock
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_linux_arm64 ./cmd/rayflock
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)_windows_amd64.exe ./cmd/rayflock
	cd dist && shasum -a 256 rayflock_darwin_* rayflock_linux_* rayflock_windows_* rayflock_blender_extension.zip rayflock_blender_runtime.tar.gz rayflock_blender_runtime.zip > SHA256SUMS

clean:
	rm -rf bin dist
