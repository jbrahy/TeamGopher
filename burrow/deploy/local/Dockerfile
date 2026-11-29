# Burrow for local use. Build context is the burrow/ directory (see compose.yaml).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /out/burrow ./cmd/burrow

# No podman here, so sandboxed builds are not available from this container.
FROM alpine:3
RUN adduser -D -H -u 10001 burrow
COPY --from=build /out/burrow /usr/local/bin/burrow
USER burrow
CMD ["sh", "-c", "burrow migrate && exec burrow serve"]
