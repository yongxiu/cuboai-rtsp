BINARY := cuboai-rtsp
DIST   := dist
DOCKER_GO := docker run --rm -v "$(CURDIR):/src" -v cuboai-go-modcache:/go/pkg/mod -w /src golang:1.24

.PHONY: test build-pi4-arm64 build-pi4-armv7 build-all clean

test:
	$(DOCKER_GO) go test -v -race ./...

build-pi4-arm64:
	@mkdir -p $(DIST)
	$(DOCKER_GO) env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-linux-arm64 ./cmd/cuboai-rtsp

build-pi4-armv7:
	@mkdir -p $(DIST)
	$(DOCKER_GO) env CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-linux-armv7 ./cmd/cuboai-rtsp

build-all: build-pi4-arm64 build-pi4-armv7

clean:
	rm -rf $(DIST)
