#!/usr/bin/env bash
# Simulates shoppers so there is traffic to observe. Works against either app.
#
#   ./loadgen.sh                         # http://localhost:8080 (Grafana stack), runs until Ctrl-C
#   ./loadgen.sh http://localhost:8081   # the Datadog stack
#   ./loadgen.sh both                    # both stacks at once (8080 and 8081)
#   ./loadgen.sh http://localhost:8080 20  # 20 shopper sessions, then stop
#
# Each session: log in, browse, add 1-4 random products, view the cart, check out.
# Some sessions also do "bad" things on purpose, so the error graphs are not flat:
#   - a wrong password (401), an unknown page (404), an invalid product (400)

SESSIONS="${2:-0}" # 0 = forever

# `./loadgen.sh both`: run one copy of this script per stack, in parallel,
# with each line labelled [grafana] or [datadog]. Ctrl-C stops both.
if [ "$1" = "both" ]; then
  self="$0"
  "$self" http://localhost:8080 "$SESSIONS" 2>&1 | sed -u 's/^/[grafana] /' &
  "$self" http://localhost:8081 "$SESSIONS" 2>&1 | sed -u 's/^/[datadog] /' &
  trap 'trap - INT TERM; kill 0 2>/dev/null; exit 0' INT TERM
  wait
  exit 0
fi

BASE_URL="${1:-http://localhost:8080}"
USERNAME="${APP_USERNAME:-dapo}"
PASSWORD="${APP_PASSWORD:-xxxxxxxxxxxxx}"

# Fail fast if nothing is listening (curl reports that as status 000).
if [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$BASE_URL/healthz")" != "200" ]; then
  echo "No shop answering at $BASE_URL" >&2
  echo "  Grafana stack: ./loadgen.sh http://localhost:8080   (cd grafana-prometheus && docker compose up -d)" >&2
  echo "  Datadog stack: ./loadgen.sh http://localhost:8081   (cd datadog && docker compose up -d)" >&2
  exit 1
fi
echo "Sending shoppers to $BASE_URL (Ctrl-C to stop)"

jar="$(mktemp)"
trap 'rm -f "$jar"; echo; echo "loadgen stopped after $n sessions"; exit 0' INT TERM EXIT

req() { # req METHOD PATH [curl args...] -> prints status code
  local method="$1" path="$2"
  shift 2
  curl -s -o /dev/null -w '%{http_code}' -b "$jar" -c "$jar" -X "$method" "$@" "$BASE_URL$path"
}

n=0
while [ "$SESSIONS" -eq 0 ] || [ "$n" -lt "$SESSIONS" ]; do
  n=$((n + 1))
  : >"$jar"
  line="session $n:"

  if [ $((RANDOM % 6)) -eq 0 ]; then
    line+=" bad-login=$(req POST /login --data-urlencode "username=$USERNAME" --data-urlencode "password=wrong")"
  fi

  line+=" login=$(req POST /login --data-urlencode "username=$USERNAME" --data-urlencode "password=$PASSWORD")"
  line+=" shop=$(req GET /shop)"

  for _ in $(seq $((RANDOM % 4 + 1))); do
    line+=" add=$(req POST /cart/add --data "product_id=$((RANDOM % 8 + 1))")"
  done

  [ $((RANDOM % 8)) -eq 0 ] && line+=" bad-product=$(req POST /cart/add --data "product_id=999")"
  [ $((RANDOM % 8)) -eq 0 ] && line+=" not-found=$(req GET /does-not-exist)"

  line+=" cart=$(req GET /cart)"
  line+=" checkout=$(req POST /checkout)"
  echo "$line"

  sleep "0.$((RANDOM % 5 + 1))"
done
