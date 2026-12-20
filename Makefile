.PHONY: build test race cross install clean

LDFLAGS := -s -w

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o ./bin/harness ./cmd/harness

test:
	HARNESS_AGENT_TOKEN= HARNESS_MCP_URL= HARNESS_HOME= CGO_ENABLED=0 go test -count=1 ./...

race:
	HARNESS_AGENT_TOKEN= HARNESS_MCP_URL= HARNESS_HOME= CC=clang CGO_ENABLED=1 go test -race -count=1 ./...

install: build
	@mkdir -p $(HOME)/.local/bin
	install -m 0755 ./bin/harness $(HOME)/.local/bin/harness

cross:
	@mkdir -p dist
	GOOS=linux  GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o dist/harness-linux-amd64  ./cmd/harness
	GOOS=linux  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o dist/harness-linux-arm64  ./cmd/harness
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o dist/harness-darwin-arm64 ./cmd/harness
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o dist/harness-darwin-amd64 ./cmd/harness

clean:
	rm -rf bin dist
