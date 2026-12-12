#!/usr/bin/env bash
# go-update.sh
set -euo pipefail

cd src

printf '\n=== Update dependencies ===\n'
go get -u ./...

printf '\n=== Tidy modules ===\n'
go mod tidy

printf '\n=== Format code ===\n'
go fmt ./...

printf '\n=== Verify dependencies ===\n'
go mod verify

printf '\nUpdate completed.\n'
