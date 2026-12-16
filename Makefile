# VERSION is stamped into main.version: the latest tag, the commits since it
# and -dirty for uncommitted changes; a bare commit hash when no tag exists.
# Outside a git checkout it is empty, and the binary falls back to the build
# info Go embeds.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)

# build compiles every package (CI relies on it), then writes the stamped
# binary to dist/whatsapp-mcp.
build:
	go build -v ./...
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o dist/whatsapp-mcp ./cmd/whatsapp-mcp

test:
	go test -race -v ./...
watch-test:
	reflex -t 50ms -s -- sh -c 'gotest -race -v ./...'

coverage:
	go test -v -coverprofile=cover.out -covermode=atomic ./...
	go tool cover -html=cover.out -o cover.html

tools:
	go install github.com/cespare/reflex@latest
	go install github.com/rakyll/gotest@latest
	go install github.com/psampaz/go-mod-outdated@latest
	go install github.com/jondot/goweight@latest
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
	go get -t -u golang.org/x/tools/cmd/cover
	go install github.com/sonatype-nexus-community/nancy@latest
	go install golang.org/x/perf/cmd/benchstat@latest
	go install github.com/cespare/prettybench@latest
	go mod tidy

lint:
	golangci-lint run --timeout 60s --max-same-issues 50 ./...
lint-fix:
	golangci-lint run --timeout 60s --max-same-issues 50 --fix ./...

audit:
	go list -json -m all | nancy sleuth

outdated:
	go list -u -m -json all | go-mod-outdated -update -direct

weight:
	goweight
