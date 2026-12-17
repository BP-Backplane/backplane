BINARY_MASTER := backplaned
BINARY_AGENT  := bp-agent
BINARY_BPCTL  := bpctl
BIN_DIR       := bin
PKG_MOD       := git.itouc.cn/Backplane/backplane

# Full cross-compile matrix: {linux,darwin,windows} x {amd64,arm64} agent probes.
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: all build build-web build-master build-agent build-bpctl build-linux build-all-platforms test vet fmt clean

all: build

build: build-web build-master build-agent build-bpctl

build-web:
	cd web && (npm ci --no-audit --no-fund || npm install --no-audit --no-fund)
	cd web && npm run build

build-master: build-web
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$(BINARY_MASTER) ./cmd/backplaned

build-agent:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT) ./cmd/bp-agent

build-bpctl:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$(BINARY_BPCTL) ./cmd/bpctl

build-linux: build-web
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_MASTER)-linux-amd64 ./cmd/backplaned
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT)-linux-amd64 ./cmd/bp-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT)-linux-arm64 ./cmd/bp-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_BPCTL)-linux-amd64 ./cmd/bpctl
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o $(BIN_DIR)/$(BINARY_BPCTL)-linux-arm64 ./cmd/bpctl

# Cross-compile the full platform matrix. The bp-agent probe does not depend on the
# embedded web assets, so web/ is intentionally not built here. Also emits the
# backplaned-linux-amd64 master binary as a cross-platform release baseline.
build-all-platforms:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_MASTER)-linux-amd64 ./cmd/backplaned
	@for platform in $(PLATFORMS); do \
		goos=$${platform%/*}; goarch=$${platform#*/}; \
		suffix=""; \
		if [ "$$goos" = "windows" ]; then suffix=".exe"; fi; \
		echo "building $(BIN_DIR)/$(BINARY_AGENT)-$$goos-$$goarch$$suffix"; \
		CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT)-$$goos-$$goarch$$suffix ./cmd/bp-agent || exit 1; \
	done

test:
	go test -count=1 -race ./...
	cd web && npm test

vet:
	go vet ./...

fmt:
	gofmt -s -w .

clean:
	rm -rf $(BIN_DIR) coverage.out
