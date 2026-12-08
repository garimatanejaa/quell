#!/usr/bin/env bash
# Head-to-head: the same debugging task, given to Claude Code twice. Once
# with only shell tools on the raw log files, once with only Quell's MCP
# tools. Records tokens, turns, cost and time, and whether each answer
# names the real cause (see answer.json).
#
#   bench/run.sh [folder] [runs]
#
# Needs: go, jq, claude (Claude Code), and quell on PATH. Each run is a
# real model call billed to your account.
set -euo pipefail

DIR=${1:-/tmp/quell-bench}
RUNS=${2:-3}
ROOT=$(cd "$(dirname "$0")/.." && pwd)

for tool in go jq claude quell; do
  command -v "$tool" >/dev/null || { echo "missing: $tool" >&2; exit 1; }
done

if [ ! -f "$DIR/answer.json" ]; then
  (cd "$ROOT" && go run ./bench/gen -out "$DIR")
fi
cd "$DIR"
rm -rf .quell
quell import logs >/dev/null 2>&1

TASK=$(cat task.md)
echo '{"mcpServers":{}}' > no-mcp.json
cat > quell-mcp.json <<JSON
{"mcpServers":{"quell":{"command":"quell","args":["mcp","--db-path","$DIR/.quell/quell.db"]}}}
JSON

RAW_TOOLS=(Read Glob Grep "Bash(zcat:*)" "Bash(zgrep:*)" "Bash(grep:*)" "Bash(ls:*)" "Bash(find:*)"
  "Bash(head:*)" "Bash(tail:*)" "Bash(wc:*)" "Bash(sort:*)" "Bash(uniq:*)" "Bash(awk:*)" "Bash(cut:*)" "Bash(jq:*)")

mkdir -p runs
for i in $(seq 1 "$RUNS"); do
  echo "run $i/$RUNS: raw logs" >&2
  claude -p "$TASK" --output-format json --mcp-config no-mcp.json --strict-mcp-config \
    --allowedTools "${RAW_TOOLS[@]}" > "runs/raw-$i.json" || true
  echo "run $i/$RUNS: quell" >&2
  claude -p "$TASK
The logs are also loaded into Quell; its MCP tools are available." --output-format json \
    --mcp-config quell-mcp.json --strict-mcp-config --allowedTools "mcp__quell__*" > "runs/quell-$i.json" || true
done

# Grade: right when the answer names everything in must_name, and how much
# of should_name it gets.
grade() {
  local result=$1 ok=1 got=0 total=0
  while read -r w; do
    grep -qiF -- "$w" <<<"$result" || ok=0
  done < <(jq -r '.must_name[]' answer.json)
  while read -r w; do
    total=$((total + 1))
    grep -qiF -- "$w" <<<"$result" && got=$((got + 1))
  done < <(jq -r '.should_name[]' answer.json)
  echo "$ok $got/$total"
}

{
  echo "| Run | Arm | Right cause | Details | Turns | Input tokens | Output tokens | Cost (USD) | Time (s) |"
  echo "|---|---|---|---|---|---|---|---|---|"
  for f in runs/*.json; do
    arm=$(basename "$f" .json)
    result=$(jq -r '.result // ""' "$f")
    read -r ok details < <(grade "$result")
    jq -r --arg arm "${arm%-*}" --arg run "${arm##*-}" --arg ok "$([ "$ok" = 1 ] && echo yes || echo no)" --arg d "$details" '
      [ $run, $arm, $ok, $d, (.num_turns // 0),
        ((.usage.input_tokens // 0) + (.usage.cache_read_input_tokens // 0) + (.usage.cache_creation_input_tokens // 0)),
        (.usage.output_tokens // 0), ((.total_cost_usd // 0) * 1000 | round / 1000), ((.duration_ms // 0) / 1000 | round)
      ] | "| " + (map(tostring) | join(" | ")) + " |"' "$f"
  done
} | tee results.md
echo "Answers are in $DIR/runs; the table is in $DIR/results.md" >&2
