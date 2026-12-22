#!/usr/bin/env bash
# Compares one MiniCDN edge with NGINX and prints a Markdown report. Needs
# Linux, nginx, wrk and the programs from ./cmd in bench/bin.
set -euo pipefail
cd "$(dirname "$0")"
DURATION=${DURATION:-10} ROUNDS=${ROUNDS:-3} CONNECTIONS=${CONNECTIONS:-64}

# In memory, so that NGINX's cache files do not touch a disk. Left behind on
# purpose: the logs are useful when something goes wrong.
work=$(mktemp -d /dev/shm/minicdn.XXXXXX)
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

bin/origin -max-age 1h 2>"$work/origin.log" & pids+=($!)
bin/edge -addr 127.0.0.1:8081 -quiet 2>"$work/edge.log" & pids+=($!)
nginx -p "$work" -c "$PWD/nginx.conf" 2>"$work/nginx.log" & pids+=($!)

# See nginx.conf for the variants.
servers=(MiniCDN NGINX NGINX-nopush NGINX-nosendfile)
port() {
  case $1 in
    MiniCDN) echo 8081 ;;
    NGINX) echo 8082 ;;
    NGINX-nopush) echo 8083 ;;
    NGINX-nosendfile) echo 8084 ;;
  esac
}

for server in "${servers[@]}"; do
  for _ in $(seq 50); do
    curl -fs -o /dev/null "http://127.0.0.1:$(port $server)/ready" && continue 2
    sleep 0.2
  done
  echo "$server did not start" >&2
  cat "$work"/*.log >&2
  exit 1
done

# ms converts wrk's "850.00us", "1.20ms" or "1.10s" to milliseconds.
ms() { awk -v v="$1" 'BEGIN { n = v + 0; if (v ~ /us$/) n /= 1000; else if (v !~ /ms$/) n *= 1000; printf "%.2f\n", n }'; }
median() { sort -n "$1" | awk '{ v[NR] = $1 } END { print v[int((NR + 1) / 2)] }'; }

echo "## MiniCDN edge vs. NGINX"
echo
echo "$(nproc) CPU cores ($(awk -F': ' '/model name/ { print $2; exit }' /proc/cpuinfo)), $(nginx -v 2>&1 | sed 's/.*: //')."
echo "Load generator, proxy and origin share the machine."
echo
echo "### Cache hits"
echo
echo "wrk, $CONNECTIONS connections, median of $ROUNDS rounds of ${DURATION}s, taking turns."
echo "NGINX uses \`sendfile\`; the variants add \`tcp_nopush\` or turn \`sendfile\` off."
echo
echo "| Object | Server | Requests/s | Median latency | p99 latency |"
echo "|---|---|---:|---:|---:|"
for size in 1000 100000; do
  for server in "${servers[@]}"; do # fill the cache
    curl -fs -o /dev/null "http://127.0.0.1:$(port $server)/bytes/$size"
  done
  for round in $(seq "$ROUNDS"); do
    for server in "${servers[@]}"; do
      f="$work/$server.$size"
      wrk -t2 -c"$CONNECTIONS" -d"${DURATION}s" --latency \
        "http://127.0.0.1:$(port $server)/bytes/$size" >"$f.$round"
      if grep -E 'Non-2xx|Socket errors' "$f.$round" >&2; then
        echo "errors during the run with $server" >&2
        exit 1
      fi
      awk '/Requests\/sec/ { print $2 }' "$f.$round" >>"$f.rps"
      ms "$(awk '$1 == "50%" { print $2 }' "$f.$round")" >>"$f.p50"
      ms "$(awk '$1 == "99%" { print $2 }' "$f.$round")" >>"$f.p99"
    done
  done
  for server in "${servers[@]}"; do
    f="$work/$server.$size"
    printf '| %d KB | %s | %.0f | %s ms | %s ms |\n' $((size / 1000)) "$server" \
      "$(median "$f.rps")" "$(median "$f.p50")" "$(median "$f.p99")"
  done
done

echo
echo "### 1000 simultaneous requests for an uncached page"
echo
echo "The origin takes 200 ms to answer. NGINX uses \`proxy_cache_lock\`."
echo
echo "| Server | Origin requests | Answers | Latency |"
echo "|---|---:|---|---|"
for server in MiniCDN NGINX; do
  page="/burst-$server"
  result=$(bin/burst -n 1000 -url "http://127.0.0.1:$(port $server)$page")
  answers=$(sed -n 's/^outcomes: map\[\(.*\)\]$/\1/p' <<<"$result")
  latency=$(sed -n '/^median:/p' <<<"$result")
  echo "| $server | $(grep -c "path=$page" "$work/origin.log") | $answers | $latency |"
done
