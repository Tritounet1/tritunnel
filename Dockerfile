# syntax=docker/dockerfile:1
# Compile on the build machine's platform and cross-compile for the target,
# so multi-platform images need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/tritunnel ./cmd/tritunnel-server

# Client image: `docker build --target client`. Copy /usr/local/bin/tritunnel
# into the container that runs your agent loop.
FROM gcr.io/distroless/static-debian12:nonroot AS client
COPY --from=build /out/tritunnel /usr/local/bin/tritunnel
ENTRYPOINT ["/usr/local/bin/tritunnel"]

# Gateway image (default target). It also holds the client binary, so one
# image serves both: COPY --from=ghcr.io/tritounet1/tritunnel /usr/local/bin/tritunnel …
FROM gcr.io/distroless/static-debian12:nonroot AS server
COPY --from=build /out/tritunnel-server /usr/local/bin/tritunnel-server
COPY --from=build /out/tritunnel /usr/local/bin/tritunnel
ENV TRITUNNEL_ADDR=:8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/tritunnel-server"]
