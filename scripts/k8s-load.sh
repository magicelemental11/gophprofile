#!/usr/bin/env bash
# Loads the cluster through the ingress to make the HPA scale the server: steady uploads and
# parallel reads of thumbnails, originals and metadata. All requests come from one IP, which every
# replica limits to 100 requests per second and 10 uploads per minute; the default pace stays under
# that at two replicas. Prints the count of each status code at the end.
#
#   scripts/k8s-load.sh                                     five minutes against gophprofile.localhost
#   WORKERS=8 scripts/k8s-load.sh                           up to four replicas, 429 until they start
#   BASE_URL=https://avatars.example.com DURATION=600 scripts/k8s-load.sh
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
  curl -s -w '\n%{http_code}' -H "X-User-ID: k8s-load-$1" -F "file=@$IMAGE" "$BASE/api/v1/avatars"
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
    curl -s --rate "$RATE/s" -w '%{http_code}\n' "${args[@]}" >>"$codes.$1" || true
  done
}

uploader() {
  local i=0
  while [ "$SECONDS" -lt "$end" ]; do
    i=$((i + 1))
    { upload "$((i % 3 + 1))" || printf "\n000"; } | tail -n 1 >>"$codes.up"
    echo >>"$codes.up"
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

echo "status codes:"
cat "$codes".* | grep . | sort | uniq -c | sort -rn
