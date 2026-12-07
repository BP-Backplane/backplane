BINARY_MASTER := backplaned
BINARY_AGENT  := bp-agent
BIN_DIR       := bin
PKG_MOD       := git.itouc.cn/Backplane/backplane

.PHONY: all build build-web build-master build-agent build-linux test vet fmt clean

all: build

build: build-web build-master build-agent

build-web:
	cd web && pnpm install --frozen-lockfile || pnpm install
	cd web && pnpm build

build-master: build-web
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$(BINARY_MASTER) ./cmd/backplaned

build-agent:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT) ./cmd/bp-agent

build-linux: build-web
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_MASTER)-linux-amd64 ./cmd/backplaned
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT)-linux-amd64 ./cmd/bp-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o $(BIN_DIR)/$(BINARY_AGENT)-linux-arm64 ./cmd/bp-agent

test:
	go test -count=1 -race ./...
	cd web && pnpm test

vet:
	go vet ./...

fmt:
	gofmt -s -w .

clean:
	rm -rf $(BIN_DIR) coverage.out
