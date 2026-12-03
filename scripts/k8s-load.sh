#!/usr/bin/env bash
set -euo pipefail

BASE=${BASE_URL:-http://gophprofile.localhost}
IMAGE=${IMAGE:-internal/handlers/assets/placeholder.png}
DURATION=${DURATION:-300}
WORKERS=${WORKERS:-5}
RATE=${RATE:-40}
UPLOAD_PAUSE=${UPLOAD_PAUSE:-7}
BATCH=200

codes=$(mktemp)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -f "$codes" "$codes".*' EXIT

upload() {
  curl -s --connect-timeout 3 --max-time 10 -w '\n%{http_code}' -H "X-User-ID: k8s-load-$1" -F "file=@$IMAGE" "$BASE/api/v1/avatars"
}

ids=()
for i in 1 2 3; do
  resp=$(upload "$i")
  id=$(printf '%s' "${resp%$'\n'*}" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  [ -n "$id" ] || { echo "seed upload failed: ${resp##*$'\n'}" >&2; exit 1; }
  ids+=("$id")
done
sleep 3

urls=()
for i in "${!ids[@]}"; do
  id=${ids[$i]}
  urls+=("$BASE/api/v1/avatars/$id?size=100x100" "$BASE/api/v1/avatars/$id?size=300x300"
    "$BASE/api/v1/avatars/$id" "$BASE/api/v1/avatars/$id/metadata"
    "$BASE/api/v1/users/k8s-load-$((i + 1))/avatar?size=100x100")
done

end=$((SECONDS + DURATION))

reader() {
  local args=() n=0
  while [ "$n" -lt "$BATCH" ]; do
    for u in "${urls[@]}"; do args+=(-o /dev/null "$u"); n=$((n + 1)); done
  done
  while [ "$SECONDS" -lt "$end" ]; do
    curl -s --connect-timeout 3 --max-time 10 --rate "$RATE/s" -w '%{http_code} %{exitcode}\n' "${args[@]}" >>"$codes.$1" || true
  done
}

uploader() {
  local i=0
  while [ "$SECONDS" -lt "$end" ]; do
    i=$((i + 1))
    if resp=$(upload "$((i % 3 + 1))"); then
      printf '%s 0\n' "${resp##*$'\n'}" >>"$codes.up"
    else
      printf '000 %s\n' "$?" >>"$codes.up"
    fi
    sleep "$UPLOAD_PAUSE"
  done
}

echo "loading $BASE for ${DURATION}s: $WORKERS readers at ${RATE} req/s each, an upload every ${UPLOAD_PAUSE}s"
for w in $(seq "$WORKERS"); do reader "$w" & done
uploader &
while [ "$SECONDS" -lt "$end" ]; do
  sleep 15
  echo "$(date +%T) requests so far: $(cat "$codes".* 2>/dev/null | grep -c . || true)"
done
wait

echo "HTTP status / curl exit code:"
cat "$codes".* | grep . | sort | uniq -c | sort -rn
