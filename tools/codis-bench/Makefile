BIN_NAME := codis-bench
OUT_DIR ?= bin
LDFLAGS ?= -s -w

.PHONY: build build-linux-amd64 build-linux-arm64 build-darwin-arm64 test race vet fmt clean

build:
	@mkdir -p $(OUT_DIR)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(OUT_DIR)/$(BIN_NAME) ./cmd/codis-bench

build-linux-amd64:
	@mkdir -p $(OUT_DIR)/linux-amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(OUT_DIR)/linux-amd64/$(BIN_NAME) ./cmd/codis-bench

build-linux-arm64:
	@mkdir -p $(OUT_DIR)/linux-arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(OUT_DIR)/linux-arm64/$(BIN_NAME) ./cmd/codis-bench

build-darwin-arm64:
	@mkdir -p $(OUT_DIR)/darwin-arm64
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(OUT_DIR)/darwin-arm64/$(BIN_NAME) ./cmd/codis-bench

test:
	go test -v -count=1 ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

clean:
	rm -rf $(OUT_DIR)
