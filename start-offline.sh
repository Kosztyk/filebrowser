#!/bin/sh
# Build the included Linux release from local files, with no registry pulls.
set -eu
cd "$(dirname "$0")"
export FILEBROWSER_DOCKERFILE=Dockerfile.offline
export FILEBROWSER_IMAGE=filebrowser-custom:4.0.3-offline
docker compose -f docker-compose.yaml config --quiet
docker compose -f docker-compose.yaml up -d --no-deps --pull never --build --wait --wait-timeout 90 filebrowser
