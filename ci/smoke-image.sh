#!/usr/bin/env bash
# Starts the image without credentials. It must stay up and answer /healthz,
# because the homelab deploys it before the secret is filled.
set -euo pipefail
image="$1"
name="smoke-$$"
docker run -d --name "$name" -p 18080:8080 "$image" >/dev/null
trap 'docker logs "$name" || true; docker rm -f "$name" >/dev/null' EXIT
for _ in $(seq 1 20); do
  if curl -fsS http://127.0.0.1:18080/healthz; then
    docker logs "$name" 2>&1 | grep -q "AURRAL_USER or AURRAL_PASSWORD is empty"
    echo "smoke test passed"
    exit 0
  fi
  sleep 1
done
echo "health endpoint never answered" >&2
exit 1
