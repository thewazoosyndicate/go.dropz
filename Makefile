VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.1.0")
BUILD_TIME := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS := -ldflags "-X main.appVersion=$(VERSION) -X main.buildTime=$(BUILD_TIME)"
# go install puts protoc plugins here; the caller's PATH rarely includes it
GOBIN := $(shell go env GOBIN)
ifeq ($(GOBIN),)
GOBIN := $(shell go env GOPATH)/bin
endif

.PHONY: all build build-darwin-universal clean proto test appimage dmg app frontend-deps frontend-build

all: proto build

build:
	@echo "Building dropz version $(VERSION)..."
	@mkdir -p bin
	go build $(LDFLAGS) -o bin/dropz cmd/dropz/main.go

# Preview transcoding needs ffmpeg bundled beside the backend (bin/ is
# packed into the app's resources). A static GPL build, latest because
# upstream deletes old ones; the
# app only spawns it, so the Apache license of dropz is unaffected.
FFMPEG_URL := https://github.com/BtbN/FFmpeg-Builds/releases/latest/download/ffmpeg-master-latest-linux64-gpl.tar.xz
bin/ffmpeg:
	@echo "Fetching static ffmpeg..."
	@mkdir -p bin
	curl -sL $(FFMPEG_URL) | tar xJ -C bin --strip-components=2 --wildcards "*/bin/ffmpeg"

# Hardware validation harness; see docs/conformance.md "Hardware validation"
probe:
	@mkdir -p bin
	go build -o bin/ble-probe cmd/ble-probe/main.go

# The generator bundled with grpc-tools is too old for google-protobuf 4, and
# the two only work together at the same version: taken from what is installed.
PROTOC_GEN_JS_VERSION = $(shell cd frontend && node -p "require('google-protobuf/package.json').version")
PROTOC_GEN_JS_OS = $(if $(filter Darwin,$(shell uname -s)),osx,linux)-$(if $(filter arm64 aarch64,$(shell uname -m)),aarch_64,x86_64)
PROTOC_GEN_JS_URL = https://github.com/protocolbuffers/protobuf-javascript/releases/download/v$(PROTOC_GEN_JS_VERSION)/protobuf-javascript-$(PROTOC_GEN_JS_VERSION)-$(PROTOC_GEN_JS_OS).tar.gz

# protoc plugins are versioned tools, not module deps: install once, pinned.
# A "go get -u" here silently upgraded go.mod on every proto regen.
proto:
	@echo "Generating protobuf code..."
	@mkdir -p internal/protocol
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
	PATH="$(GOBIN):$$PATH" protoc -I=proto -I=include -I=/usr/local/include -I=/usr/include \
        --go_out=internal/protocol/ --go_opt=paths=source_relative \
		--go-grpc_out=internal/protocol/ --go-grpc_opt=paths=source_relative \
		--go_opt=Mservice.proto=github.com/dropz/dropz/internal/protocol \
		--go_opt=Mgopro.proto=github.com/dropz/dropz/internal/protocol \
		--go_opt=Mconfig.proto=github.com/dropz/dropz/internal/protocol \
		--go_opt=Mvideo.proto=github.com/dropz/dropz/internal/protocol \
		--go_opt=Mcommon.proto=github.com/dropz/dropz/internal/protocol \
		--go-grpc_opt=Mservice.proto=github.com/dropz/dropz/internal/protocol \
		--go-grpc_opt=Mgopro.proto=github.com/dropz/dropz/internal/protocol \
		--go-grpc_opt=Mconfig.proto=github.com/dropz/dropz/internal/protocol \
		--go-grpc_opt=Mvideo.proto=github.com/dropz/dropz/internal/protocol \
		--go-grpc_opt=Mcommon.proto=github.com/dropz/dropz/internal/protocol \
		proto/*.proto
	@if [ -f proto/*_grpc.pb.go ] || [ -f proto/*.pb.go ]; then \
		mv proto/*.pb.go internal/protocol/ 2>/dev/null || true; \
		mv proto/*_grpc.pb.go internal/protocol/ 2>/dev/null || true; \
	fi
	@rm -rf github.com
	@echo "Generating JavaScript protobuf code..."
	@mkdir -p tmp/protoc-gen-js
	curl -fsSL $(PROTOC_GEN_JS_URL) | tar xz -C tmp/protoc-gen-js
	protoc --plugin=protoc-gen-js=tmp/protoc-gen-js/bin/protoc-gen-js -I=proto -I=include -I=/usr/local/include -I=/usr/include \
		--js_out=import_style=commonjs:frontend/src/proto proto/*.proto
	cd frontend && npx grpc_tools_node_protoc \
		--grpc_out=grpc_js:./src/proto \
		--proto_path=../proto \
		../proto/*.proto
	@echo "Protobuf code generation complete."

build-darwin-universal: wifi-helper
	@echo "Building universal macOS binary..."
	@mkdir -p bin
	CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o bin/dropz-amd64 cmd/dropz/main.go
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o bin/dropz-arm64 cmd/dropz/main.go
	lipo -create bin/dropz-amd64 bin/dropz-arm64 -output bin/dropz
	@rm bin/dropz-amd64 bin/dropz-arm64

# networksetup alone reports success without connecting on macOS 15
wifi-helper:
	@echo "Building wifi_join helper..."
	@mkdir -p bin
	swiftc scripts/wifi_join.swift -o bin/wifi_join

appimage: build frontend-build bin/ffmpeg
	@echo "Building AppImage..."
	cd frontend && npx electron-builder --linux AppImage
	@echo "AppImage built: frontend/dist/Dropz.AppImage"

dmg: build-darwin-universal frontend-build
	@echo "Building macOS DMG..."
	cd frontend && npx electron-builder --mac dmg
	@echo "DMG built in frontend/dist/"

app: build frontend-build
	@echo "Building desktop app..."
	cd frontend && npx electron-builder

frontend-deps:
	cd frontend && npm install

frontend-build:
	@echo "Building Svelte frontend..."
	cd frontend && npx vite build

test:
	@echo "Running tests..."
	go test -v ./...

clean:
	@echo "Cleaning up..."
	rm -rf bin/
	rm -f internal/protocol/*.pb.go
	rm -f frontend/src/proto/*_pb.js
	rm -f frontend/src/proto/*_grpc_pb.js

run:
	@echo "Running dropz..."
	./bin/dropz

deps:
	@echo "Installing dependencies..."
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
	go mod tidy
