GO ?= go
SQLC ?= sqlc
TEST_FLAGS ?=

export GOOS GOARCH GOARM GOARM64

.PHONY: build lint test test-unit test-integration test-jails test-live test-live-opencode vendors sqlc vet-sqlc-local

build:
	CGO_ENABLED=0 $(GO) build -mod=vendor -o bin/abiline ./cmd/abiline
	CGO_ENABLED=0 $(GO) build -mod=vendor -o bin/abi-cli ./cmd/abi-cli

lint:
	@files=$$(gofmt -l cmd pkg) || exit 1; \
	if [ -n "$$files" ]; then \
		printf 'Run gofmt on:\n%s\n' "$$files"; \
		exit 1; \
	fi
	CGO_ENABLED=0 $(GO) vet -mod=vendor -tags=integration,live ./...

test: test-unit test-integration

test-unit:
	CGO_ENABLED=0 $(GO) test -mod=vendor ./... $(TEST_FLAGS)

test-integration:
	CGO_ENABLED=0 $(GO) test -mod=vendor -tags=integration -run '^TestIntegration' ./... $(TEST_FLAGS)

test-jails: LIVE_RUN = ^TestLiveOpenCode$$/^Jails$$
test-live: LIVE_RUN = ^TestLiveOpenCode$$
test-live-opencode: LIVE_RUN = ^TestLiveOpenCode$$/^Agent$$
test-jails test-live test-live-opencode:
	CGO_ENABLED=0 $(GO) test -mod=vendor -tags=live -run '$(LIVE_RUN)' -count=1 -parallel 2 -v ./pkg/runner $(TEST_FLAGS)

vendors:
	$(GO) mod tidy
	$(GO) mod vendor

sqlc:
	cd pkg/db && $(SQLC) generate --no-remote

vet-sqlc-local:
	cd pkg/db && $(SQLC) vet --no-remote
