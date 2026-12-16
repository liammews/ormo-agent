BINARY := ormo-agent
TARGETS := linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64 windows/arm64
# ormo-probe runs only on Ormo's own Linux probe hosts.
PROBE_TARGETS := linux/amd64 linux/arm64
# One version for everything: AgentVersion in types.go.
VERSION := $(shell sed -n 's/^const AgentVersion = "\(.*\)"$$/\1/p' types.go)
PROBE_LDFLAGS := -s -w -X main.version=$(VERSION)

.DEFAULT_GOAL := build
.PHONY: build release vet clean version-check

version-check:
	@test -n "$(VERSION)" || { echo "couldn't read AgentVersion from types.go" >&2; exit 1; }

build: version-check
	mkdir -p bin
	go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) .
	go build -trimpath -ldflags="-s -w" -o bin/ormo ./cmd/ormo
	go build -trimpath -ldflags="$(PROBE_LDFLAGS)" -o bin/ormo-probe ./cmd/ormo-probe

# Same cross-compile as the release workflow.
release: version-check
	mkdir -p dist
	@for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; ext=""; if [ "$$os" = windows ]; then ext=".exe"; fi; \
		echo "Building dist/$(BINARY)-$$os-$$arch$$ext"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="-s -w" -o dist/$(BINARY)-$$os-$$arch$$ext . || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="-s -w" -o dist/ormo-$$os-$$arch$$ext ./cmd/ormo || exit 1; \
	done
	@for t in $(PROBE_TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; \
		echo "Building dist/ormo-probe-$$os-$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="$(PROBE_LDFLAGS)" -o dist/ormo-probe-$$os-$$arch ./cmd/ormo-probe || exit 1; \
	done
	cd dist && sha256sum ormo-* > checksums.txt

vet:
	go vet ./...
	test -z "$$(gofmt -l .)"

clean:
	rm -rf bin dist
