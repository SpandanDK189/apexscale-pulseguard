#!/bin/sh
set -e

PORT="${PORT:-8080}"
export PORT

if [ -x /app/store ]; then
    echo "Starting Go Target Store binary on 0.0.0.0:${PORT}..."
    exec /app/store
fi

echo "Starting Go Target Store Service on 0.0.0.0:${PORT}..."
exec go run .
