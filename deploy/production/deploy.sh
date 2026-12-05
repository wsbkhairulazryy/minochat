#!/bin/bash
# Deploys (or updates) MinoChat on this server: pull the image, apply
# database migrations, restart, and check it's healthy.
#   MINOCHAT_IMAGE=ghcr.io/wsbkhairulazryy/minochat:v1.0.0 ./deploy.sh
set -euo pipefail
cd "$(dirname "$0")"
[ -f .env ] || { echo "create .env from .env.production.example first" >&2; exit 1; }
set -a; . ./.env; set +a

# SKIP_PULL=1 uses an image built on this machine instead.
[ "${SKIP_PULL:-}" = "1" ] || docker compose pull app worker
docker compose up -d postgres redis
docker compose run --rm app migrate up
docker compose up -d --remove-orphans

echo -n "waiting for https://${DOMAIN}/readyz "
for i in $(seq 60); do
	# shellcheck disable=SC2086 # CURL_OPTS may hold several flags
	if curl -fsS ${CURL_OPTS:-} "https://${DOMAIN}/readyz" >/dev/null 2>&1; then
		echo "ok"
		exit 0
	fi
	echo -n "."
	sleep 2
done
echo
echo "MinoChat didn't become ready; see: docker compose logs --tail=100 app" >&2
exit 1
