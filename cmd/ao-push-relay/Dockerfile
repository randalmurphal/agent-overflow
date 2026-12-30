# syntax=docker/dockerfile:1
FROM golang:1.27 AS builder
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/modernc-memory/go.mod ./third_party/modernc-memory/go.mod
COPY cmd/ao-push-relay ./cmd/ao-push-relay
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/ao-push-relay ./cmd/ao-push-relay

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/ao-push-relay /ao-push-relay
EXPOSE 8080
ENTRYPOINT ["/ao-push-relay"]
