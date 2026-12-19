# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/gin-demo .

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /out/gin-demo /gin-demo
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/gin-demo"]
