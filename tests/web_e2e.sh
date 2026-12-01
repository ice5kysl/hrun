#!/bin/bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TEMP_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/hrun-web-e2e.XXXXXX")"
SERVER_PID=""
FIRST_PID=""
cleanup() {
  for pid in "$FIRST_PID" "$SERVER_PID"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" >/dev/null 2>&1 || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  rm -rf "$TEMP_ROOT"
}
trap cleanup EXIT

fail() {
  printf 'Web 端到端测试失败：%s\n' "$1" >&2
  exit 1
}

request() {
  curl -fsS -H "X-HRun-Token: $TOKEN" "$@"
}

start_server() {
  local log_file="$1"
  : > "$log_file"
  HRUN_DB_FILE="$TEMP_ROOT/hrun.db" HRUN_PROJECTS_FILE="$TEMP_ROOT/projects.conf" \
    "$TEMP_ROOT/hrun" web --port 0 --no-browser > "$log_file" 2>&1 &
  SERVER_PID=$!
  URL=""
  for ((attempt = 0; attempt < 50; attempt++)); do
    while IFS= read -r line; do
      case "$line" in
        "HRun Web："*) URL="${line#HRun Web：}" ;;
      esac
    done < "$log_file"
    [[ -n "$URL" ]] && break
    kill -0 "$SERVER_PID" 2>/dev/null || fail "服务提前退出：$(cat "$log_file")"
    sleep 0.1
  done
  [[ -n "$URL" ]] || fail "等待服务启动超时"
  TOKEN="${URL#*token=}"
  BASE_URL="${URL%%\?*}"
  BASE_URL="${BASE_URL%/}"
  [[ "$TOKEN" != "$URL" && -n "$TOKEN" ]] || fail "启动地址缺少管理令牌"
}

cd "$ROOT_DIR"
go build -o "$TEMP_ROOT/hrun" ./cmd/hrun

# Prepare fake local codes folder for scan e2e test
mkdir -p "$TEMP_ROOT/codes/MySuite/client/.git" "$TEMP_ROOT/codes/MySuite/server/.git"

start_server "$TEMP_ROOT/server-first.log"

PAGE="$(curl -fsS "$URL")"
[[ "$PAGE" == *"HRun · 项目管理"* ]] || fail "管理页面未正常返回"

STATUS="$(curl -sS -o /dev/null -w '%{http_code}' -H 'X-HRun-Token: wrong' "$BASE_URL/api/workspace")"
[[ "$STATUS" == "403" ]] || fail "错误令牌未返回 403"

# Update local host (id=1) scan root & add an SSH host
RESPONSE="$(request -X PUT -H 'Content-Type: application/json' \
  --data "{\"name\":\"本机 Mac\",\"kind\":\"local\",\"destination\":\"local\",\"scanRoots\":[\"$TEMP_ROOT/codes\"]}" \
  "$BASE_URL/api/hosts/1")"
[[ "$RESPONSE" == *'"kind":"local"'* ]] || fail "更新本机端失败：$RESPONSE"

RESPONSE="$(request -X POST -H 'Content-Type: application/json' \
  --data '{"name":"Mac Studio","kind":"ssh","destination":"e2e@example.com","scanRoots":["/srv/codes"]}' \
  "$BASE_URL/api/hosts")"
[[ "$RESPONSE" == *'"id":2'* ]] || fail "创建 SSH 端失败：$RESPONSE"

# Create group
RESPONSE="$(request -X POST -H 'Content-Type: application/json' \
  --data '{"name":"核心产品"}' "$BASE_URL/api/groups")"
[[ "$RESPONSE" == *'"id":1'* ]] || fail "创建分组失败：$RESPONSE"

# Restart to verify single-instance replacement + persistence
FIRST_PID="$SERVER_PID"
FIRST_TOKEN="$TOKEN"
FIRST_BASE_URL="$BASE_URL"
start_server "$TEMP_ROOT/server-second.log"
[[ "$TOKEN" != "$FIRST_TOKEN" ]] || fail "重启后管理令牌未更新"
STOPPED=0
for ((attempt = 0; attempt < 50; attempt++)); do
  if ! kill -0 "$FIRST_PID" 2>/dev/null; then
    STOPPED=1
    break
  fi
  sleep 0.1
done
[[ "$STOPPED" -eq 1 ]] || fail "第二次启动未关闭旧进程"
wait "$FIRST_PID" 2>/dev/null || true
FIRST_PID=""

if curl -fsS --max-time 1 -H "X-HRun-Token: $FIRST_TOKEN" "$FIRST_BASE_URL/api/workspace" >/dev/null 2>&1; then
  fail "旧服务在替换后仍可访问"
fi

# Verify scan discovers MySuite + client + server
SCAN_RESP="$(request -X POST -H 'Content-Type: application/json' --data '{"hostIds":[1]}' "$BASE_URL/api/scan")"
[[ "$SCAN_RESP" == *'"slug":"mysuite"'* && "$SCAN_RESP" == *'"slug":"mysuite/client"'* && "$SCAN_RESP" == *'"slug":"mysuite/server"'* ]] || fail "扫描结果不符：$SCAN_RESP"

# Create parent project with 2 endpoints + M:N tags + child project
RESPONSE="$(request -X POST -H 'Content-Type: application/json' \
  --data '{"name":"App","slug":"app","groupId":1,"gitUrl":"git@github.com:org/app.git","defaultHarness":"kimi","defaultHostId":1,"locations":[{"hostId":1,"path":"/tmp/app"},{"hostId":2,"path":"/srv/app"}],"tags":["go","active"]}' \
  "$BASE_URL/api/projects")"
[[ "$RESPONSE" == *'"slug":"app"'* && "$RESPONSE" == *'"gitKey":"github.com/org/app"'* && "$RESPONSE" == *'"active"'* && "$RESPONSE" == *'"go"'* ]] || fail "创建多端多标签项目失败：$RESPONSE"

RESPONSE="$(request -X POST -H 'Content-Type: application/json' \
  --data '{"name":"App Client","slug":"app/client","parentId":1,"defaultHarness":"agy","locations":[{"hostId":1,"path":"/tmp/app/client"}],"tags":["active","frontend"]}' \
  "$BASE_URL/api/projects")"
[[ "$RESPONSE" == *'"parentId":1'* && "$RESPONSE" == *'"groupId":1'* && "$RESPONSE" == *'"frontend"'* ]] || fail "创建子项目失败：$RESPONSE"

# Verify analytics, smart-group suggest, tags API, and SPA routes
TAGS_RESP="$(request "$BASE_URL/api/tags")"
[[ "$TAGS_RESP" == *'"name":"active"'* && "$TAGS_RESP" == *'"name":"go"'* && "$TAGS_RESP" == *'"name":"frontend"'* ]] || fail "标签接口异常：$TAGS_RESP"
AN_RESP="$(request "$BASE_URL/api/analytics")"
[[ "$AN_RESP" == *'"totalProjects":2'* && "$AN_RESP" == *'"multiHostProjects":1'* && "$AN_RESP" == *'"byGitProvider":['* && "$AN_RESP" == *'"missingDescList":['* ]] || fail "数据分析接口异常：$AN_RESP"

SG_RESP="$(request -X POST -H 'Content-Type: application/json' --data '{"strategy":"smart","onlyUngrouped":false}' "$BASE_URL/api/groups/suggest")"
[[ "$SG_RESP" == *'"suggestions":['* ]] || fail "智能分组建议接口异常：$SG_RESP"

# Verify harnesses API & default persistence
HARNESS_RESP="$(request "$BASE_URL/api/harnesses")"
[[ "$HARNESS_RESP" == *'"id":"agy"'* && "$HARNESS_RESP" == *'"id":"kimi"'* && "$HARNESS_RESP" == *'"id":"claude"'* ]] || fail "Harnesses 接口异常：$HARNESS_RESP"
HARNESS_SET="$(request -X PUT -H 'Content-Type: application/json' --data '{"harness":"kimi"}' "$BASE_URL/api/harnesses/default")"
[[ "$HARNESS_SET" == *'"defaultHarness":"kimi"'* ]] || fail "设置默认 Harness 失败：$HARNESS_SET"

COOKIE_JAR="$TEMP_ROOT/cookies.txt"
curl -fsS -c "$COOKIE_JAR" "$URL" >/dev/null
for spa_path in /projects /projects/1 /groups /groups/1 /tags /hosts /hosts/1 /harnesses /scan /analytics /about; do
  SPA_PAGE="$(curl -fsS -b "$COOKIE_JAR" "$BASE_URL$spa_path")"
  [[ "$SPA_PAGE" == *"HRun · 项目管理"* ]] || fail "SPA 路由 $spa_path 未正常返回页面"
done
SPA_404="$(curl -sS -b "$COOKIE_JAR" -o /dev/null -w '%{http_code}' "$BASE_URL/nonexistent-route")"
[[ "$SPA_404" == "404" ]] || fail "未知路由应返回 404，实际得到 $SPA_404"

STATUS="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE -H "X-HRun-Token: $TOKEN" "$BASE_URL/api/hosts/2")"
[[ "$STATUS" == "409" ]] || fail "删除使用中的端未返回 409"

RESPONSE="$(request -X DELETE "$BASE_URL/api/projects/1")"
[[ "$RESPONSE" == *'"ok":true'* ]] || fail "删除父项目失败：$RESPONSE"

RESPONSE="$(request -X DELETE "$BASE_URL/api/hosts/2")"
[[ "$RESPONSE" == *'"ok":true'* ]] || fail "删除空闲 SSH 端失败：$RESPONSE"

printf 'Web 端到端测试通过：统一 Go 二进制完成单实例替换、SQLite v2 持久化、本机/远端双端、分组与父子项目、目录扫描、数据分析、智能分组及 SPA 路由。\n'
