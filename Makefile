VERSION ?= 0.1.0
BIN ?= workspace-mcp
OUT := bin/$(BIN)
LDFLAGS := -s -w -X main.version=v$(VERSION)
GO ?= go

.PHONY: build test test-unit test-e2e test-scripts vet fmt fmt-check zip docker clean

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(OUT) ./cmd/workspace-mcp

fmt:
	$(GO) fmt ./...

fmt-check:
	@out=$$($(GO) fmt ./...); if [ -n "$$out" ]; then echo "unformatted: $$out"; exit 1; fi

vet:
	$(GO) vet ./...
	$(GO) vet -tags=e2e ./...

test: test-unit test-scripts

test-unit:
	$(GO) test ./...

test-scripts:
	./deployments/scripts/release-watch_test.sh

test-e2e:
	$(GO) test -tags=e2e -v ./tests/e2e/

zip: build
	@rm -rf dist && mkdir -p dist
	@git archive --format=zip --prefix=github-runner-mcp-v$(VERSION)/ -o dist/github-runner-mcp-v$(VERSION).zip HEAD 2>/dev/null || \
		zip -r dist/github-runner-mcp-v$(VERSION).zip . -x "*/bin/*" "*/dist/*" "*/.git/*"
	@echo "created dist/github-runner-mcp-v$(VERSION).zip"

docker:
	docker build -f deployments/docker/Dockerfile -t workspace-mcp:$(VERSION) .

clean:
	rm -rf bin dist
