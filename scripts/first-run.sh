#!/usr/bin/env bash
# 首启漏斗脚本化（MISON-9 验收项）：
#   server 起来 -> superade init（首启建 owner+workspace）-> superade login -> auth/me
# 前置：
#   SUPERADE_DATABASE_URL  指向干净的 PostgreSQL 17
#   SUPERADE_KEY_FILE      密钥文件（0600，{"jwt","chain","data"} base64 JSON），
#                          或 SUPERADE_KEY_JWT/CHAIN/DATA 环境变量
# 用法：bash scripts/first-run.sh
# 退出码非 0 即失败；只清理本脚本自己启动的 server 进程。
set -euo pipefail

: "${SUPERADE_DATABASE_URL:?need SUPERADE_DATABASE_URL}"
command -v go >/dev/null || { echo "go toolchain missing"; exit 1; }

cd "$(dirname "$0")/.."
PORT="${SUPERADE_HTTP_ADDR:-:18099}"
HTTP="http://127.0.0.1:${PORT#:}"
LOG="/tmp/superade-first-run.$$.log"

mkdir -p bin
go build -o bin/server ./cmd/server
go build -o bin/superade ./cmd/cli

# 迁移到当前库。迁移按序整文件执行、无版本表，SUPERADE_DATABASE_URL 必须指向空库
# （复跑前先 drop/create database，例如：psql -c 'DROP DATABASE superade_funnel' -c 'CREATE DATABASE superade_funnel'）。
./bin/superade migrate -url "$SUPERADE_DATABASE_URL" up

SUPERADE_HTTP_ADDR="$PORT" ./bin/server >"$LOG" 2>&1 &
SERVER_PID=$!
trap 'kill "$SERVER_PID" 2>/dev/null || true; rm -f "$LOG"' EXIT

# 健康探针（带总时限，不裸等）。
i=0
until curl -fsS --connect-timeout 1 --max-time 2 "$HTTP/healthz" >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -ge 50 ]; then echo "server not healthy; log:"; cat "$LOG"; exit 1; fi
  sleep 0.2
done

EMAIL="owner-$(date +%s)@local.test"
SLUG="funnel-$(date +%s)"
# 一次性口令（临时库、跑完即弃）；动态生成，仓库内不留静态凭据字样。
SUPERADE_PASSWORD="fr-$RANDOM$RANDOM"
export SUPERADE_PASSWORD

echo "== init (bootstrap owner)"
INIT_OUT="$(./bin/superade init --server "$HTTP" --email "$EMAIL" --name "Funnel Owner" \
  --workspace "$SLUG" --workspace-name "漏斗空间")"
echo "$INIT_OUT" | grep -q '"ok": *true' || { echo "init failed: $INIT_OUT"; exit 1; }

echo "== login"
LOGIN_OUT="$(./bin/superade login --server "$HTTP" --email "$EMAIL")"
echo "$LOGIN_OUT" | grep -q '"ok": *true' || { echo "login failed: $LOGIN_OUT"; exit 1; }

TOKEN="$(printf '%s' "$LOGIN_OUT" | sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p')"
curl -fsS -H "Authorization: Bearer $TOKEN" "$HTTP/api/v1/auth/me" | grep -q '"role":"owner"' \
  || { echo "auth/me check failed"; exit 1; }

echo "== second bootstrap must 409"
CODE="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$HTTP/api/v1/auth/bootstrap" \
  -H 'Content-Type: application/json' \
  -d '{"email":"late@local.test","password":"late-passphrase-12","workspace_slug":"late-slug"}')"
[ "$CODE" = "409" ] || { echo "expected 409, got $CODE"; exit 1; }

echo "== CLI 最小集（MISON-15）：doctor 三查结构 + issue list 机器可读"
# daemon 尚未启动：server/credentials 必须 pass，runtime 检查存在即可（fail 是预期）。
DOCTOR_OUT="$(./bin/superade doctor --server "$HTTP")" || DOCTOR_RC=$?
DOCTOR_RC="${DOCTOR_RC:-0}"
[ "$DOCTOR_RC" -ne 0 ] || { echo "doctor should exit non-zero without runtime"; exit 1; }
for want in '"name": *"server"' '"name": *"credentials"' '"name": *"runtime"'; do
  echo "$DOCTOR_OUT" | grep -Eq "$want" || { echo "doctor missing check: $want -> $DOCTOR_OUT"; exit 1; }
done
if command -v jq >/dev/null; then
  echo "$DOCTOR_OUT" | jq -e '.checks[] | select(.name=="server") | select(.status=="pass")' >/dev/null \
    || { echo "doctor server check not pass: $DOCTOR_OUT"; exit 1; }
  echo "$DOCTOR_OUT" | jq -e '.checks[] | select(.name=="credentials") | select(.status=="pass")' >/dev/null \
    || { echo "doctor credentials check not pass: $DOCTOR_OUT"; exit 1; }
fi
ISSUE_OUT="$(./bin/superade issue list --server "$HTTP")"
echo "$ISSUE_OUT" | grep -Eq '"ok": *true' || { echo "issue list not ok: $ISSUE_OUT"; exit 1; }
if command -v jq >/dev/null; then
  echo "$ISSUE_OUT" | jq -e '.data.items | type=="array"' >/dev/null \
    || { echo "issue list items not array: $ISSUE_OUT"; exit 1; }
fi
# 参数错误必须结构化非 0 退出（agent-first 契约）。
set +e
ERR_OUT="$(./bin/superade issue create --server "$HTTP" 2>/dev/null)"
ERR_RC=$?
set -e
[ "$ERR_RC" -ne 0 ] || { echo "issue create without --title must fail"; exit 1; }
echo "$ERR_OUT" | grep -Eq '"code": *"invalid_args"' || { echo "usage error not structured: $ERR_OUT"; exit 1; }

echo "FIRST-RUN OK"
