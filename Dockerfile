FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=arm64
ARG TARGETVARIANT=""

RUN GOARM_VAL="" && \
    if [ "$TARGETARCH" = "arm" ] && [ "$TARGETVARIANT" = "v7" ]; then GOARM_VAL="7"; fi && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=$GOARM_VAL \
    go build -trimpath -ldflags="-s -w" -o /out/cuboai-rtsp ./cmd/cuboai-rtsp

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/cuboai-rtsp /usr/local/bin/cuboai-rtsp

EXPOSE 8554
ENTRYPOINT ["/usr/local/bin/cuboai-rtsp"]
CMD ["serve", "-config", "/config/config.yaml"]
