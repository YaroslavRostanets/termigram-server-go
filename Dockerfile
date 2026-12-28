# syntax=docker/dockerfile:1
# Works on linux/amd64 and linux/arm64 (Raspberry Pi with a 64-bit OS). Pure Go, no C toolchain.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/server ./cmd/benchdata

FROM alpine:3.22
RUN apk add --no-cache ca-certificates
ENV NODE_ENV=production PORT=3000
WORKDIR /app
COPY --from=builder /out/ ./
# Same UID as `node` in the NestJS image, so both can use one data volume
RUN mkdir data && chown 1000:1000 data
USER 1000:1000
EXPOSE 3000
HEALTHCHECK --interval=30s --timeout=5s --start-period=40s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/health" || exit 1
ENTRYPOINT ["/app/server"]
