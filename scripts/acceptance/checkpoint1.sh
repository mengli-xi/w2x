#!/usr/bin/env bash
# 检查点 1 验收：w2x setup 与 Session 生命周期。
#
# 做什么：构建 bin/w2x → w2x setup → 在临时 workspace 里 session new（自动 attach）→ curl 经代理访问本地
# HTTP 服务 → status/list → stop（代理不再转发、storage 保留）→ start（再次转发）→ detach/attach →
# kill（storage 删除、receipt 生效）。前后对比：全局 w2 的路径与版本没被改动，本次 Session 没有残留进程。
#
# 默认使用真实 HOME：状态写在 ~/.w2x/go-v1/，Whistle 私有安装在 ~/.w2x/go-v1/runtime/whistle/，
# Session 的 Whistle storage 在真实 WHISTLE_PATH 下，kill 时删除。设 W2X_CP1_HOME=<目录> 可整体换到
# 一个临时 HOME 里演练（同时把 WHISTLE_PATH 放到该目录下），不碰真实环境。
#
# 设 W2X_BIN=<产物路径> 时直接用该产物、不再 make build（用同一个 distribution 产物顺序回归检查点 1–5 时用它，
# 见 docs/acceptance.md）；没设时构建仓库 bin/w2x，行为与以前一致。
# 依赖：go、node、npm（setup 需要）、curl、jq、python3。任何一步不符合预期就退出 1，并尝试 kill 本次 Session。

set -euo pipefail

# 本机常见的 NO_PROXY=127.0.0.1 会让 curl 绕过 -x 直连目标，「经代理成功」就证明不了任何事。
# 经代理的请求一律加 --noproxy ''；直连本地服务的探测用 --noproxy '*'，也不走环境里的系统代理。
via_proxy() { curl -sS --noproxy '' --max-time "$1" -x "http://127.0.0.1:$2" "$3"; }
direct() { curl -s --noproxy '*' --max-time 2 "$1"; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
w2x="${W2X_BIN:-$repo_root/bin/w2x}"
session_name="cp1-$(date +%H%M%S)-$RANDOM"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/w2x-cp1.XXXXXX")"
session_id=""
http_pid=""

if [[ -n "${W2X_CP1_HOME:-}" ]]; then
  mkdir -p "$W2X_CP1_HOME"
  export HOME="$W2X_CP1_HOME"
  export WHISTLE_PATH="$W2X_CP1_HOME/whistle-data"
  echo "演练模式：HOME=$HOME WHISTLE_PATH=$WHISTLE_PATH"
fi

step() { printf '\n==> %s\n' "$*"; }
fail() { printf '\n[失败] %s\n' "$*" >&2; exit 1; }
pass() { printf '    [通过] %s\n' "$*"; }

cleanup() {
  local code=$?
  if [[ -n "$http_pid" ]]; then kill "$http_pid" 2>/dev/null || true; fi
  # session_id 只在 kill 成功后清空；不管以什么方式退出，只要它还有值就说明本次 Session 还在，必须收尾。
  if [[ -n "$session_id" ]]; then
    [[ $code -ne 0 ]] || code=1
    echo "清理：kill 本次 Session $session_id"
    "$w2x" session kill "$session_id" >/dev/null 2>&1 || echo "清理失败，请手动执行：$w2x session kill $session_id"
  fi
  rm -rf "$work_dir"
  exit $code
}
trap cleanup EXIT

global_w2_snapshot() {
  local path
  path="$(command -v w2 || true)"
  echo "path=$path"
  if [[ -n "$path" ]]; then echo "version=$(w2 -V 2>/dev/null | head -1)"; fi
}

if [[ -n "${W2X_BIN:-}" ]]; then
  step "使用 W2X_BIN=$w2x"
  [[ -x "$w2x" ]] || fail "W2X_BIN=$w2x 不是可执行文件"
else
  step "构建 bin/w2x"
  (cd "$repo_root" && make build >/dev/null)
fi
"$w2x" --version

step "记录改动前的全局 w2 状态"
before_w2="$(global_w2_snapshot)"
echo "$before_w2"

step "w2x setup：把 Whistle 2.10.9 装进 w2x 私有目录"
setup_json="$("$w2x" setup)"
echo "$setup_json" | jq -c '.data | {changed, whistle: {version: .whistle.version, source: .whistle.source}}'
[[ "$(echo "$setup_json" | jq -r '.data.whistle.version')" == "2.10.9" ]] || fail "setup 解析出的 Whistle 版本不是 2.10.9"
pass "setup 完成"

step "在临时 workspace 里 session new $session_name"
cd "$work_dir"
# 旧检查点的空基线不受宿主后来配置的 default profile 影响；注入另由 profile.sh 验收。
new_json="$("$w2x" session new "$session_name" --no-global-plugins --no-default-profile)" || fail "session new 失败：$new_json"
session_id="$(echo "$new_json" | jq -r '.data.session.session.id')"
port="$(echo "$new_json" | jq -r '.data.session.durable.currentRun.port')"
lifecycle="$(echo "$new_json" | jq -r '.data.session.session.lifecycle')"
echo "    id=$session_id port=$port lifecycle=$lifecycle"
[[ "$lifecycle" == "running" ]] || fail "new 之后 lifecycle 不是 running"
pass "Session 已创建并运行"

step "起一个本地 HTTP 服务，经代理访问"
mkdir -p "$work_dir/site"
echo "w2x-checkpoint1-ok" > "$work_dir/site/hello.txt"
http_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
python3 -m http.server "$http_port" --bind 127.0.0.1 --directory "$work_dir/site" >/dev/null 2>&1 &
http_pid=$!
disown "$http_pid" 2>/dev/null || true
for _ in $(seq 1 50); do direct "http://127.0.0.1:$http_port/hello.txt" >/dev/null && break; sleep 0.1; done
body="$(via_proxy 10 "$port" "http://127.0.0.1:$http_port/hello.txt")" || fail "经代理请求失败"
[[ "$body" == "w2x-checkpoint1-ok" ]] || fail "经代理拿到的内容不对：$body"
pass "curl -x 经代理拿到正确内容"

step "session status（不带参数，靠 workspace attachment 找到 Session）"
status_json="$("$w2x" session status)" || fail "session status 失败：$status_json"
echo "$status_json" | jq -c '.data | {id: .session.id, lifecycle: .session.lifecycle, health: .health.status}'
[[ "$(echo "$status_json" | jq -r '.data.session.id')" == "$session_id" ]] || fail "status 命中的不是本次 Session"
pass "status 命中本次 Session"

step "session list --format ndjson"
"$w2x" session list --format ndjson | jq -c 'select(.type=="item") | .data | {name: .session.name, lifecycle: .session.lifecycle}' || fail "session list 失败"
pass "list 正常输出"

step "session stop（不带参数）"
stop_json="$("$w2x" session stop)" || fail "session stop 失败：$stop_json"
[[ "$(echo "$stop_json" | jq -r '.data.session.session.lifecycle')" == "stopped" ]] || fail "stop 之后不是 stopped"
if via_proxy 3 "$port" "http://127.0.0.1:$http_port/hello.txt" >/dev/null 2>&1; then
  fail "stop 之后代理仍在转发"
fi
pass "已停止，代理不再转发"

step "session start（不带参数）"
start_json="$("$w2x" session start)" || fail "session start 失败：$start_json"
port="$(echo "$start_json" | jq -r '.data.session.durable.currentRun.port')"
body="$(via_proxy 10 "$port" "http://127.0.0.1:$http_port/hello.txt")" || fail "start 后经代理请求失败"
[[ "$body" == "w2x-checkpoint1-ok" ]] || fail "start 后经代理拿到的内容不对：$body"
pass "重新启动（端口 ${port}），代理恢复转发"

step "session detach / attach"
"$w2x" session detach >/dev/null || fail "detach 失败"
if "$w2x" session status >/dev/null 2>&1; then fail "detach 之后不带参数的 status 仍然找到了 Session"; fi
"$w2x" session attach "$session_name" >/dev/null || fail "attach 失败"
"$w2x" session status >/dev/null || fail "重新 attach 之后 status 失败"
pass "detach 后找不到，attach 后又能找到"

step "session kill $session_id"
storage_name="$(echo "$start_json" | jq -r '.data.session.durable.storage')"
kill_json="$("$w2x" session kill "$session_id")" || fail "session kill 失败：$kill_json"
echo "$kill_json" | jq -c '.data | {changed, resources}'
again="$("$w2x" session status "$session_id" 2>&1 || true)"
echo "$again" | grep -q 'SESSION_ALREADY_KILLED' || fail "kill 之后按 UUID 查 status 没有返回 SESSION_ALREADY_KILLED"
session_id=""
pass "已永久删除，按 UUID 查询返回 SESSION_ALREADY_KILLED"

step "对比改动前后"
after_w2="$(global_w2_snapshot)"
[[ "$before_w2" == "$after_w2" ]] || fail "全局 w2 变了：之前 [$before_w2] 之后 [$after_w2]"
pass "全局 w2 路径与版本未变"
if pgrep -f "$storage_name" >/dev/null; then fail "kill 之后仍有本次 storage 的进程"; fi
if pgrep -f 'w2x-go1-' >/dev/null; then echo "    [注意] 还有别的 w2x-go1- 进程在跑（可能是你自己建的 Session）"; fi
pass "本次 Session 没有残留进程"

printf '\n检查点 1 验收全部通过。\n'
