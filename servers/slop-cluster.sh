#!/usr/bin/env bash
# Local multi-node SlopenSearch topology matching servers/opensearch-cluster.sh:
#   main cluster   (ss-main):   a1, a2 in zone dc1; a3, a4 in zone dc2
#                               a1..a3 cluster_manager-eligible, a4 data-only
#   remote cluster (ss-remote): b1 in zone dc3 (separate cluster, for CCS)
#
# usage: SLOP_BIN=/path/to/slopensearch servers/slop-cluster.sh <up|down|status|env|stop-node N|kill-node N|start-node N>
set -euo pipefail

BIN="${SLOP_BIN:?set SLOP_BIN to the Go or Rust slopensearch binary}"
ID="${SS_CLUSTER_ID:-0}"
DIR="${SS_CLUSTER_DIR:-/tmp/slopensearch-slop-cluster-$ID}"
TOKEN="${SLOP_TRANSPORT_TOKEN:-slop-cluster-token-$ID}"
(( ID >= 0 && ID <= 3 )) || { echo "SS_CLUSTER_ID must be 0..3" >&2; exit 1; }
OFF=$((ID * 100))

NODES=(a1 a2 a3 a4 b1)
declare -A CLUSTER=([a1]=ss-main [a2]=ss-main [a3]=ss-main [a4]=ss-main [b1]=ss-remote)
declare -A ZONE=([a1]=dc1 [a2]=dc1 [a3]=dc2 [a4]=dc2 [b1]=dc3)
declare -A ROLES=(
  [a1]=cluster_manager,data,ingest,remote_cluster_client
  [a2]=cluster_manager,data,ingest,remote_cluster_client
  [a3]=cluster_manager,data,ingest,remote_cluster_client
  [a4]=data,ingest,remote_cluster_client
  [b1]=cluster_manager,data,ingest,remote_cluster_client
)
declare -A HTTP=([a1]=$((9411 + OFF)) [a2]=$((9412 + OFF)) [a3]=$((9413 + OFF))
                 [a4]=$((9414 + OFF)) [b1]=$((9421 + OFF)))
declare -A TRANSPORT=([a1]=$((9811 + OFF)) [a2]=$((9812 + OFF)) [a3]=$((9813 + OFF))
                      [a4]=$((9814 + OFF)) [b1]=$((9821 + OFF)))

MAIN_SEEDS="127.0.0.1:${TRANSPORT[a1]},127.0.0.1:${TRANSPORT[a2]},127.0.0.1:${TRANSPORT[a3]},127.0.0.1:${TRANSPORT[a4]}"

pidfile() { echo "$DIR/$1/pid"; }

running() {
  local pf; pf="$(pidfile "$1")"
  [[ -f "$pf" ]] && kill -0 "$(cat "$pf")" 2>/dev/null
}

start_node() {
  local n="$1"
  [[ -n "${CLUSTER[$n]:-}" ]] || { echo "unknown node $n" >&2; exit 1; }
  running "$n" && return 0
  mkdir -p "$DIR/$n/data" "$DIR/$n/logs"
  local seeds="" initial=""
  if [[ "${CLUSTER[$n]}" == ss-main ]]; then
    seeds="$MAIN_SEEDS"
    initial="a1,a2,a3"
  fi
  HOST=127.0.0.1 \
  PORT="${HTTP[$n]}" \
  SLOP_DATA_DIR="$DIR/$n/data" \
  SLOP_CLUSTER_NAME="${CLUSTER[$n]}-$ID" \
  SLOP_NODE_NAME="$n" \
  SLOP_NODE_ROLES="${ROLES[$n]}" \
  SLOP_NODE_ATTRS="zone=${ZONE[$n]}" \
  SLOP_TRANSPORT_PORT="${TRANSPORT[$n]}" \
  SLOP_TRANSPORT_TOKEN="$TOKEN" \
  SLOP_SEED_HOSTS="$seeds" \
  SLOP_INITIAL_CLUSTER_MANAGER_NODES="$initial" \
  "$BIN" >"$DIR/$n/stdout.log" 2>&1 &
  echo $! >"$(pidfile "$n")"
}

stop_node() {
  local n="$1" sig="$2" pf pid
  pf="$(pidfile "$n")"
  [[ -f "$pf" ]] || return 0
  pid="$(cat "$pf")"
  kill "-$sig" "$pid" 2>/dev/null || true
  for _ in $(seq 50); do
    kill -0 "$pid" 2>/dev/null || { rm -f "$pf"; return 0; }
    sleep 0.1
  done
  kill -9 "$pid" 2>/dev/null || true
  rm -f "$pf"
}

case "${1:-}" in
  up)
    for n in "${NODES[@]}"; do start_node "$n"; done
    ;;
  down)
    for n in "${NODES[@]}"; do stop_node "$n" TERM; done
    ;;
  status)
    for n in "${NODES[@]}"; do
      if running "$n"; then
        echo "$n: up (http=:${HTTP[$n]} transport=:${TRANSPORT[$n]})"
      else
        echo "$n: down"
      fi
    done
    ;;
  env)
    echo "export OS_CLUSTER_URLS='http://127.0.0.1:${HTTP[a1]},http://127.0.0.1:${HTTP[a2]},http://127.0.0.1:${HTTP[a3]},http://127.0.0.1:${HTTP[a4]}'"
    echo "export OS_REMOTE_URL='http://127.0.0.1:${HTTP[b1]}'"
    echo "export OS_CLUSTER_CTL='SLOP_BIN=$BIN SS_CLUSTER_ID=$ID SS_CLUSTER_DIR=$DIR $PWD/servers/slop-cluster.sh'"
    ;;
  stop-node)  stop_node "${2:?node}" TERM ;;
  kill-node)  stop_node "${2:?node}" KILL ;;
  start-node) start_node "${2:?node}" ;;
  *) echo "usage: $0 <up|down|status|env|stop-node N|kill-node N|start-node N>" >&2; exit 2 ;;
esac
