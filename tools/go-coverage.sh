#!/usr/bin/env bash
# go-coverage.sh
set -euo pipefail

mkdir -p ./user

(
  cd src
  go test -coverpkg=./... -coverprofile=../user/coverage.out ./...
  go tool cover -func=../user/coverage.out
  go tool cover -html=../user/coverage.out -o ../user/coverage.html
)
