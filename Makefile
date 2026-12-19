.PHONY: build test vet package clean

PLUGIN_BIN := bin/fleet-desktop
WORKER_ARM64 := bin/desktop-worker-linux-arm64

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o $(PLUGIN_BIN) ./cmd/fleet-desktop
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o $(WORKER_ARM64) ./cmd/desktop-worker

test:
	go test -race ./...

vet:
	go vet ./...

package:
	node scripts/package-plugin-release.mjs --all-targets --version ci-local

clean:
	rm -rf bin dist-release dist-stage
