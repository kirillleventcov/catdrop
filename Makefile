# catdrop builds with nothing but Go: 'go build ./cmd/catdrop' is enough. This
# file only saves typing, and builds the release archives.

BIN       := bin
DIST      := dist
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# REGISTRY is the registry of public nodes the build uses when the person
# running it has added none, as https://...#regkey:... (comma separated for
# several). Empty by default: catdrop then asks for one, or for a relay.
REGISTRY  ?=
LDFLAGS   := -s -w -X main.version=$(VERSION) -X main.defaultRegistries=$(REGISTRY)
GOFLAGS   := -trimpath
CMDS      := ./cmd/catdrop ./cmd/catnode ./cmd/cathop
PLATFORMS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

.PHONY: build install test test-go test-js web dist dev-node deploy-cloudflare clean

# The three programs, into ./bin.
build:
	@mkdir -p $(BIN)
	go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN)/ $(CMDS)

# The three programs, into $GOBIN.
install:
	go install $(GOFLAGS) -ldflags '$(LDFLAGS)' $(CMDS)

test: test-go test-js

# Includes the end-to-end tests, which run real transfers through a relay
# started inside the test.
test-go:
	go vet ./...
	go test ./...

test-js:
	cd worker && bun install --frozen-lockfile && bun test
	cd web && bun install --frozen-lockfile && bun test && bun run typecheck

# The browser client: main.wasm and the page, into web/public. A node serves
# that directory with --web-dir.
web:
	cd web && bun install --frozen-lockfile && bun run build

# A node on this machine for trying things out: relay, hop and broker on
# loopback, with a self-signed certificate. It prints what to run next.
dev-node: build
	$(BIN)/catnode --dev

# The browser app and the broker on your Cloudflare account; no relay. With
# DOMAIN=drop.example.org, at that name instead of a workers.dev one.
DOMAIN ?=
deploy-cloudflare: web
	cd web/worker && bun install --frozen-lockfile && bun run deploy $(if $(DOMAIN),--domain=$(DOMAIN))

# Release archives for every platform, into ./dist. No C compiler is needed
# for any of them.
dist:
	@rm -rf $(DIST) && mkdir -p $(DIST)
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		name=catdrop-$(VERSION)-$$os-$$arch; \
		echo "==> $$name"; \
		mkdir -p $(DIST)/$$name; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch \
			go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(DIST)/$$name/ $(CMDS); \
		cp LICENSE README.md $(DIST)/$$name/; \
		if [ $$os = windows ]; then \
			(cd $(DIST) && zip -qr $$name.zip $$name); \
		else \
			tar -C $(DIST) -czf $(DIST)/$$name.tar.gz $$name; \
		fi; \
		rm -rf $(DIST)/$$name; \
	done
	@cd $(DIST) && (sha256sum *.tar.gz *.zip 2>/dev/null || shasum -a 256 *.tar.gz *.zip) > SHA256SUMS && cat SHA256SUMS

clean:
	rm -rf $(BIN) $(DIST)
