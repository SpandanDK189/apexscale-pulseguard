# Stage 1: Build Vite frontend
FROM node:20-alpine AS frontend
WORKDIR /app
COPY package*.json ./
RUN npm install
COPY . .
RUN npm run build

# Stage 2: Build Go SPA server
FROM golang:1.24-alpine AS server
WORKDIR /src
COPY go.mod server.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o /spa-server server.go

# Stage 3: Minimal runtime image
FROM alpine:latest
RUN apk --no-cache add ca-certificates
WORKDIR /app
COPY --from=frontend /app/dist ./dist
COPY --from=server /spa-server /app/spa-server

EXPOSE 8080
ENV PORT=8080 \
    DIST_DIR=/app/dist

ENTRYPOINT ["/app/spa-server"]
