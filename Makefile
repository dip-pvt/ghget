
APP := ghget
SRC := ghget.go
BIN := bin

.PHONY: all build linux macos windows clean

all: build

build:
	go build -ldflags="-s -w" -o $(BIN)/$(APP) $(SRC)

linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o $(BIN)/$(APP)-linux-amd64 $(SRC)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o $(BIN)/$(APP)-linux-arm64 $(SRC)

macos:
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o $(BIN)/$(APP)-darwin-amd64 $(SRC)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o $(BIN)/$(APP)-darwin-arm64 $(SRC)

clean:
	rm -rf $(BIN)
