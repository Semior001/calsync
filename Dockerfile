FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
# cache mounts keep modules and compiled packages in the builder, so a
# source change recompiles only what changed
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# after go mod download: a new BUILD_DATE on every build keeps the module layer
ARG VERSION=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X 'main.version=${VERSION}' -X 'main.buildDate=${BUILD_DATE}'" -o /calsync .

FROM alpine:3.22
# ca-certificates for Google and the ICS feeds; zoneinfo is embedded in the binary
RUN apk add --no-cache ca-certificates \
    # a named volume mounted here copies this ownership when first used
    && mkdir -p /data \
    && chown 1000:1000 /data
COPY --from=build /calsync /usr/local/bin/calsync
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/calsync"]
CMD ["serve"]
