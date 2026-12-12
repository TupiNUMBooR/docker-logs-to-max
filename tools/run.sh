#!/usr/bin/env bash
# run.sh
set -euo pipefail

cleanup() {
  local status=$? cleanup_status=0
  printf '\n=== Stop containers ===\n'
  docker compose down --remove-orphans || cleanup_status=$?
  if (( status == 0 )); then
    status=$cleanup_status
  fi
  exit "$status"
}

printf '\n=== Remove old containers ===\n'
docker compose down --remove-orphans

trap cleanup EXIT

printf '\n=== Build and start ===\n'
docker compose up --build
