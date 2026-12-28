# Multi-stage build for PulseGuard Autonomous Agent (Go)
FROM golang:1.24-alpine AS builder

WORKDIR /app
COPY go.mod ./
COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o /agent ./cmd/agent

FROM alpine:latest
RUN apk --no-cache add ca-certificates

WORKDIR /app
COPY --from=builder /agent /app/agent

ENTRYPOINT ["/app/agent", "-mode", "live"]
