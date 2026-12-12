# Dockerfile
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src

RUN apk add --no-cache ca-certificates
COPY certs/ /usr/local/share/ca-certificates/
RUN update-ca-certificates

COPY src/go.* ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY src/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go test -mod=readonly ./...

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/etc/ssl/certs /out/tmp && \
    chmod 1777 /out/tmp && \
    cp /etc/ssl/certs/ca-certificates.crt /out/etc/ssl/certs/ && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath \
    -ldflags="-s -w -X=main.version=${VERSION:?}" -o /out/server .

COPY LICENSE /out/

FROM scratch
COPY --from=build /out/ /
ENTRYPOINT ["/server"]
