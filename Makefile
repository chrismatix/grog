
## TEST
ifeq ($(update-all),true)
UPDATE_FLAG := -update-all
else
UPDATE_FLAG :=
endif

ifneq ($(update),)
UPDATE_ALL_FLAG := -update=$(update)
else
UPDATE_ALL_FLAG :=
endif

unit-test:
	@gotestsum -- -race -tags duckdb ./internal/...

full-test:
	@echo "Clearing test infrastructure:"
	./.github/reset_test_infra.sh
	REQUIRES_CREDENTIALS=true $(MAKE) test

# TODO combine all this cover data and show on github using
# https://github.com/tj-actions/coverage-badge-go
# https://dustinspecker.com/posts/go-combined-unit-integration-code-coverage/
test: build-with-coverage
	@rm -fr coverdata
	@mkdir -p coverdata/unit coverdata/integration
	@gotestsum -- -race -tags duckdb -timeout 360s -cover ./internal/... -test.gocoverdir="$$(pwd)/coverdata/unit"

	@echo ""
	@echo "Running integration tests."
	@gotestsum --format testname -- -timeout 360s ./integration/... $(UPDATE_FLAG) $(UPDATE_ALL_FLAG)
	@go tool covdata percent -i=$$(find coverdata -type d -mindepth 1 | paste -sd, -)
	@go tool covdata textfmt -i=$$(find coverdata -type d -mindepth 1 | paste -sd, -) -o coverdata/coverage_all.out
	@grep -v '/internal/proto/gen/' coverdata/coverage_all.out > coverdata/coverage.out
	@go tool cover -html=coverdata/coverage.out -o=coverdata/coverage-details.html

	@echo ""
	@go run ./tools/coveragereport coverdata/coverage.out coverdata


check-coverage: test
	@go tool covdata textfmt -i=$$(find coverdata -type d -mindepth 1 | paste -sd, -) -o coverdata/profile.txt
	@go tool cover -html=profile.txt


## LINT
# Runs every check that CI gates on. Set TREEFMT_CI=true to bypass the formatter cache.
lint: prek golangci-lint nilaway

prek:
	@prek run --all-files

golangci-lint:
	@golangci-lint run ./...

# Nil-panic analysis (https://github.com/uber-go/nilaway).
# Suppress a false positive with a `//nolint:nilaway` comment on the offending line.
nilaway:
	@nilaway -exclude-test-files ./...


## BUILD
# Version and build metadata
VERSION   ?= $(shell git describe --tags --always 2>/dev/null)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null)
DATE      ?= $(shell date +%FT%T%z)

LD_FLAGS = -ldflags "$(STRIP_FLAGS) \
	-X 'main.version=$(VERSION)' \
	-X 'main.commit=$(COMMIT)' \
	-X 'main.buildDate=$(DATE)'"

build: gen-proto
	@go build -tags duckdb -o dist/grog $(LD_FLAGS)

# The unit tests run with -race, which forces atomic counters; covdata cannot merge mixed modes.
build-with-coverage:
	@go build -tags duckdb -cover -covermode=atomic -o dist/grog $(LD_FLAGS)

release-pkl:
	echo $(VERSION)
	@cd pkl && VERSION=$(VERSION) pkl project package


# Build the slim (no DuckDB, static) and full release binaries for the current GOOS/GOARCH.
# Called by CI matrix; locally: make release-build GOOS=darwin GOARCH=arm64
release-build: STRIP_FLAGS = -s -w
release-build: gen-proto
	@echo "Building for $(GOOS)/$(GOARCH)"
	@mkdir -p dist
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build $(LD_FLAGS) -o dist/grog-$(GOOS)-$(GOARCH)
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -tags duckdb $(LD_FLAGS) -o dist/grog-full-$(GOOS)-$(GOARCH)
	@cd dist && for binary in grog-$(GOOS)-$(GOARCH) grog-full-$(GOOS)-$(GOARCH); do shasum -a 256 $$binary > $$binary.sha256; done

gen-proto:
	@protoc \
		--proto_path=internal/proto/schema \
		--go_out=internal/proto/gen \
		--go_opt=paths=source_relative \
     	internal/proto/schema/*.proto

# Clean built binaries
clean:
	@rm -rf dist

## RUN
run:
	@go run main.go $(MAKECMDGOALS)

run-repo: build
	@cd integration/test_repos/$(path) && ../../dist/grog $(MAKECMDGOALS)

gen-docs: # Re-generate cli docs
	cd docs && go run gen_docs.go

.DEFAULT_GOAL := build
