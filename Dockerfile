# backstash for in-cluster use: the binary plus the tools it shells out to (kubectl, pg_dump, pg_restore).
# pg_dump must match the server's Postgres major version, so build one image per major:
#   docker build --build-arg PG_MAJOR=16 --build-arg VERSION=v1.2.3 -t backstash:v1.2.3-pg16 .
ARG GO_VERSION=1.27
ARG ALPINE_VERSION=3.22

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/backstash ./cmd/backstash

FROM alpine:${ALPINE_VERSION}
ARG PG_MAJOR=16
RUN apk add --no-cache ca-certificates tar kubectl "postgresql${PG_MAJOR}-client" \
    && adduser -D -u 10001 backstash
COPY --from=build /out/backstash /usr/local/bin/backstash
USER 10001
# Config comes from BACKSTASH_HOST_CONFIG / BACKSTASH_APP_CONFIG or a mounted config dir.
ENV BACKSTASH_CONFIG_DIR=/etc/backstash
ENTRYPOINT ["backstash"]
