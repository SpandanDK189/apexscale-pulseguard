# Multi-stage build for Go Target Store Service
FROM golang:1.24-alpine AS builder

WORKDIR /app
COPY go.mod ./
COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o /store .

FROM alpine:latest
RUN apk --no-cache add ca-certificates

WORKDIR /app
COPY --from=builder /store /app/store
RUN chmod +x /app/store

EXPOSE 8080

ENTRYPOINT ["/app/store"]
