#!/bin/bash
# Restores a MinoChat database backup. This REPLACES the current data.
#   ./restore.sh backups/minochat-20261205-0230.dump
set -euo pipefail
cd "$(dirname "$0")"
file="${1:?usage: ./restore.sh backups/minochat-YYYYmmdd-HHMM.dump}"
[ -f "$file" ] || { echo "no such file: $file" >&2; exit 1; }
read -r -p "Replace the current database with $(basename "$file")? Type RESTORE: " answer
[ "$answer" = "RESTORE" ] || { echo "cancelled"; exit 1; }

docker compose stop app worker
docker compose cp "$file" postgres:/tmp/restore.dump
docker compose exec -T postgres pg_restore --username=minochat --dbname=minochat --clean --if-exists --no-owner /tmp/restore.dump
docker compose exec -T postgres rm -f /tmp/restore.dump
docker compose run --rm app migrate up
docker compose start app worker
echo "restored $(basename "$file")"
