BINARY := ormo-agent
TARGETS := linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64 windows/arm64

.PHONY: build release vet clean

build:
	mkdir -p bin
	go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) .
	go build -trimpath -ldflags="-s -w" -o bin/ormo ./cmd/ormo

# Same cross-compile as the release workflow.
release:
	mkdir -p dist
	@for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; ext=""; if [ "$$os" = windows ]; then ext=".exe"; fi; \
		echo "Building dist/$(BINARY)-$$os-$$arch$$ext"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="-s -w" -o dist/$(BINARY)-$$os-$$arch$$ext . || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="-s -w" -o dist/ormo-$$os-$$arch$$ext ./cmd/ormo || exit 1; \
	done
	cd dist && sha256sum ormo-* > checksums.txt

vet:
	go vet ./...
	test -z "$$(gofmt -l .)"

clean:
	rm -rf bin dist
