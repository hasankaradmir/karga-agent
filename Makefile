.PHONY: build dist test test-integration test-e2e scenario test-linux lint fmt envoy-image

build:
	go build -o bin/karga-agent ./cmd/karga-agent

# dist builds the archives scripts/install.sh installs, and their checksums.txt.
DIST_TARGETS ?= linux/amd64 linux/arm64
dist:
	rm -rf dist && mkdir -p dist
	set -e; for t in $(DIST_TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; name=karga-agent_$${os}_$${arch}; \
		mkdir -p dist/$$name; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-s -w" -o dist/$$name/karga-agent ./cmd/karga-agent; \
		COPYFILE_DISABLE=1 tar --no-xattrs -czf dist/$$name.tar.gz -C dist/$$name karga-agent -C $(CURDIR) README.md CHANGELOG.md LICENSE deploy/systemd/karga-agent.service; rm -rf dist/$$name; \
	done
	cd dist && if command -v sha256sum >/dev/null; then sha256sum *.tar.gz; else shasum -a 256 *.tar.gz; fi > checksums.txt
	@echo "install: KARGA_DOWNLOAD_URL=file://$(CURDIR)/dist sh scripts/install.sh"

test:
	go test -race ./...

# Needs a reachable Docker daemon (DOCKER_HOST or the active docker context).
test-integration:
	go test -tags integration -race -count=1 ./...

# Builds karga-agent and the karga CLI (from KARGA_CLI_SRC, default ../karga-cli) and drives them
# against Docker.
test-e2e:
	go test -tags e2e -count=1 ./tests/e2e/...

# Drives karga-agent and the karga CLI (KARGA_CLI_SRC, default ../karga-cli) through installs,
# upgrades, backups, repairs, a crash and its resume against Docker (Linux: make test-linux TARGETS=scenario).
scenario:
	scripts/scenario.sh

lint:
	golangci-lint run

fmt:
	golangci-lint fmt

# Runs TARGETS in a Linux VM (OrbStack or Lima): the gateway and release proxy are Linux-only.
TARGETS ?= test-integration test-e2e
test-linux:
	scripts/linux-vm.sh $(TARGETS)

# envoy-image prints the Envoy image karga-agent runs (CI pulls it ahead of the tests).
envoy-image:
	@sed -n 's/^const DefaultImage = "\(.*\)"$$/\1/p' internal/adapters/envoy/envoy.go
