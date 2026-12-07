#!/usr/bin/env bash
# ADR 0021 验收：profile 文件编辑、快照注入、优先级、批量编辑边界与 m:/s: 完全相等。
# 默认真实 HOME；W2X_PROFILE_HOME=/tmp/<短目录> 同时切换 HOME 与 WHISTLE_PATH。
# W2X_BIN=<绝对产物路径> 跳过构建；否则 make build。setup 可能下载固定 Whistle 运行时。
# 所有自建临时目录固定在 /tmp 短路径，避免 starting 派生文件名超过 255 字节。
# 依赖：go（未指定产物时）、node/npm、curl、jq、python3、pgrep。仅在宿主机运行。
# 不覆盖已有 global/default；仅清理本次创建且摘要未被外部更改的全局 profile。
# Session 只按本次 UUID kill，不按进程命令行模式杀进程；失败退出 1，保留未收敛现场。

set -euo pipefail
unset W2X_SESSION W2X_FORMAT || true
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
w2x="${W2X_BIN:-$repo_root/bin/w2x}"
ambient_home="$HOME"
work_dir="$(mktemp -d /tmp/wp.XXXXXX)"
project="$work_dir/p"
session_name="profile-$(date +%H%M%S)-$RANDOM"
session_id=""
control_id=""
# 失败的 new 可能已发布 state；只从本次回执或精确名称索引恢复 UUID，不按名称猜进程。
pending_name=""
storages=""
http_pid=""
global_created=false
global_digest=""
snapshots_ready=false

step() { printf '\n==> %s\n' "$*"; }
pass() { printf '    [通过] %s\n' "$*"; }
fail() { printf '\n[失败] %s\n' "$*" >&2; exit 1; }

global_w2_snapshot() {
  local path
  path="$(command -v w2 || true)"
  printf 'path=%s\n' "$path"
  if [[ -n "$path" ]]; then HOME="$ambient_home" "$path" -V; fi
}
# pgrep 只用于确认本次精确 storage（含 UUID）是否残留，绝不用它的结果授权 kill。
check_residuals() {
  local storage code
  for storage in $storages; do
    [[ -n "$storage" && "$storage" == w2x-go1-* ]] || return 1
    for _ in $(seq 1 60); do
      code=0
      pgrep -f -- "$storage" >/dev/null || code=$?
      [[ $code -ne 1 ]] || break
      [[ $code -eq 0 ]] || return 1
      sleep 1
    done
    [[ $code -eq 1 ]] || { printf '残留或无法检查 storage：%s\n' "$storage" >&2; return 1; }
  done
}
cleanup() {
  local code=$? id current keep=false
  trap - EXIT
  [[ $code -eq 0 ]] || code=1
  if [[ -n "$pending_name" ]]; then
    # new 没有成功回执时，只认本次随机名称的严格 UUID v4 索引。
    id="$(jq -er '.sessionId | select(test("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"))' \
      "$HOME/.w2x/go-v1/names/$pending_name.json" 2>/dev/null)" || id=""
    if [[ -n "$id" ]]; then
      "$w2x" session kill "$id" >/dev/null 2>&1 || { keep=true; printf '清理失败：HOME=%s %s session kill %s\n' "$HOME" "$w2x" "$id" >&2; }
    fi
    code=1
  fi
  for id in "$control_id" "$session_id"; do
    [[ -n "$id" ]] || continue
    code=1
    printf '清理：kill 本次 Session %s\n' "$id"
    "$w2x" session kill "$id" >/dev/null 2>&1 || { keep=true; printf '清理失败：HOME=%s %s session kill %s\n' "$HOME" "$w2x" "$id" >&2; }
  done
  if [[ -n "$http_pid" ]]; then
    kill -TERM "$http_pid" 2>/dev/null || true
    wait "$http_pid" 2>/dev/null || true
    http_pid=""
  fi
  if $global_created; then
    current="$("$w2x" profile show global/default 2>/dev/null | jq -er '.data.digest')" || current=""
    if [[ -n "$global_digest" && "$current" == "$global_digest" ]]; then
      "$w2x" profile remove global/default >/dev/null || { code=1; keep=true; }
    else
      printf 'global/default 已被外部更改或无法读取，保留文件，请人工核对。\n' >&2
      code=1; keep=true
    fi
  fi
  if ! check_residuals; then code=1; keep=true; fi
  if $snapshots_ready; then
    current="$(global_w2_snapshot)" && [[ "$current" == "$before_w2" ]] || { printf '全局 w2 快照变化或读取失败\n' >&2; code=1; }
  fi
  cd /
  if $keep; then printf '保留验收现场：%s（演练 HOME 不自动删除）\n' "$work_dir" >&2; else rm -rf "$work_dir"; fi
  if [[ $code -eq 0 ]]; then printf '\nprofile 验收全部通过；Session 无残留，全局 w2 未变。\n'; fi
  exit "$code"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

for tool in node npm curl jq python3 pgrep; do command -v "$tool" >/dev/null || fail "找不到 $tool"; done
if [[ -n "${W2X_PROFILE_HOME:-}" ]]; then
  # /tmp 在 macOS 上 realpath 为 /private/tmp；调用方 HOME 同样须短且绝不指向真实 HOME。
  case "$W2X_PROFILE_HOME" in /tmp/* | /private/tmp/*) ;; *) fail 'W2X_PROFILE_HOME 须为 /tmp 下的短路径';; esac
  mkdir -p "$W2X_PROFILE_HOME"
  profile_home="$(cd "$W2X_PROFILE_HOME" && pwd -P)"
  [[ "$profile_home" != "$(cd "$ambient_home" && pwd -P)" ]] || fail '演练 HOME 不能是真实 HOME'
  case "$profile_home" in /tmp/* | /private/tmp/*) ;; *) fail '演练 HOME 的 realpath 不在 /tmp 下';; esac
  [[ ${#profile_home} -le 40 ]] || fail '演练 HOME 太长，请用 /tmp 下的短目录（最多 40 字符）'
  export HOME="$profile_home" WHISTLE_PATH="$profile_home/w"
  printf '演练模式：HOME=%s WHISTLE_PATH=%s\n' "$HOME" "$WHISTLE_PATH"
fi

step '构建或复用产物'
if [[ -z "${W2X_BIN:-}" ]]; then
  (cd "$repo_root" && make build)
fi
[[ "$w2x" == /* && -x "$w2x" ]] || fail 'W2X_BIN 须为绝对路径的可执行产物'
"$w2x" --version

step '只读记录全局 w2 状态；拒绝覆盖已有 global/default'
before_w2="$(global_w2_snapshot)"
snapshots_ready=true
[[ ! -e "$HOME/.w2x/profiles/default.json" && ! -L "$HOME/.w2x/profiles/default.json" ]] ||
  fail 'global/default 已存在，不修改；请用 W2X_PROFILE_HOME=/tmp/<新短目录> 重跑'
# 先建本任务项目目录，阻止项目查找落到 /tmp 的祖先配置；不手写 profile JSON。
mkdir -p "$project/.w2x/profiles"
cd "$project"

step '通过 CLI 建项目 default、全局 default 和具名 profile'
"$w2x" profile create project/default >/dev/null
"$w2x" values add project-reply from-project --profile project/default >/dev/null
# 状态码是单值协议，同一 URL 命中不同层时只有排前面的生效，不能用多匹配协议来证明优先级。
# 下层 priority=999、高层 priority=0，证明跨层偏移优先于层内值。
"$w2x" rules add r '* statusCode://201' --priority 999 --profile project/default >/dev/null
global_json="$("$w2x" profile create global/default)"
global_created=true
global_digest="$(printf '%s' "$global_json" | jq -er '.data.digest')"
global_json="$("$w2x" rules add r '* statusCode://204' --priority 999 --profile global/default)"
global_digest="$(printf '%s' "$global_json" | jq -er '.data.digest')"
"$w2x" profile create project/named >/dev/null
"$w2x" rules add r '* statusCode://202' --priority 0 --profile project/named >/dev/null
"$w2x" profile list | jq -e '[.data[].profile] | contains(["global/default","project/default","project/named"])' >/dev/null
pass 'profile 文件由 CLI 建立，项目 Value 已写入'

step '准备 Whistle 和本地 HTTP 服务'
"$w2x" setup >/dev/null
# 让服务自己绑定 port=0，发布端口后再探测 ready，不做先占端口再释放的竞态分配。
python3 - "$work_dir" <<'PY' >"$work_dir/http.log" 2>&1 &
import http.server, pathlib, sys
root = pathlib.Path(sys.argv[1])
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header('Content-Length', '6')
        self.end_headers()
        self.wfile.write(b'origin')
    def log_message(self, *args): pass
server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
(root / 'port').write_text(str(server.server_port))
server.serve_forever()
PY
http_pid=$!
for _ in $(seq 1 100); do
  [[ ! -s "$work_dir/port" ]] || break
  kill -0 "$http_pid" 2>/dev/null || fail '本地 HTTP 服务启动失败'
  sleep 0.1
done
[[ -s "$work_dir/port" ]] || fail '本地 HTTP 服务未发布端口'
http_port="$(<"$work_dir/port")"
url="http://127.0.0.1:$http_port/profile"
[[ "$(curl -fsS --noproxy '*' --max-time 3 "$url")" == origin ]] || fail '本地 HTTP 服务未就绪'

step '新建 Session 并核对三个注入来源'
[[ ! -e "$HOME/.w2x/go-v1/names/$session_name.json" ]] || fail '本次随机 Session 名已存在'
pending_name="$session_name"
new_json="$("$w2x" session new "$session_name" --profile project/named --no-global-plugins)"
session_id="$(printf '%s' "$new_json" | jq -er '.data.session.session.id')"
pending_name=""
port="$(printf '%s' "$new_json" | jq -er '.data.session.health.port')"
storages="$storages $(printf '%s' "$new_json" | jq -er '.data.session.durable.storage')"
export W2X_SESSION="$session_id"
"$w2x" session status "$session_id" | jq -e '
  [.data.durable.profiles[] | [.level,.name,.layer]] ==
  [["project","named","profile"],["project","default","project-default"],["global","default","global-default"]]
  and all(.data.durable.profiles[]; (.path | startswith("/")) and (.digest | test("^[0-9a-f]{64}$")))' >/dev/null
"$w2x" values show project-reply | jq -e '.data.value == "from-project"' >/dev/null
"$w2x" rules add own '* statusCode://203' --priority 0 >/dev/null
"$w2x" values add own-reply from-session >/dev/null
"$w2x" rules list >"$work_dir/rules.json"
jq -e '.command.dataVersion == 2 and [.data[] | [.name,.layer,.priority,(.profile // null)]] ==
  [["own","session",0,null],["project.named.r","profile",0,"project/named"],
   ["project.default.r","project-default",999,"project/default"],["global.default.r","global-default",999,"global/default"]]' \
  "$work_dir/rules.json" >/dev/null
expect_status() {
  local want="$1" got
  got="$(curl -sS --noproxy '' --max-time 10 -o /dev/null -w '%{http_code}' -x "http://127.0.0.1:$port" "$url")"
  [[ "$got" == "$want" ]] || fail "同一 URL 的状态码为 $got，预期 $want"
}
expect_status 203
pass 'Session > 具名 > 项目默认 > 全局默认，前缀和层内 priority 正确；自有规则先生效'

step 'clear 保留全部注入规则，update 不提升注入层'
jq -S '[.data[] | select(.profile != null) | del(.revision)]' "$work_dir/rules.json" >"$work_dir/injected.json"
"$w2x" rules clear | jq -e '.data.changed and .data.ruleCount == 3' >/dev/null
"$w2x" rules list | jq -S '[.data[] | del(.revision)]' >"$work_dir/after-clear.json"
cmp -s "$work_dir/injected.json" "$work_dir/after-clear.json" || fail 'clear 改变了注入项'
expect_status 202
# 改源 profile 不影响已创建 Session；也不影响稍后的无默认对照 Session。
"$w2x" rules update r '* statusCode://503' --profile project/named >/dev/null
expect_status 202
"$w2x" rules update project.named.r '* statusCode://206' --priority 1 >/dev/null
"$w2x" rules show project.named.r | jq -e '.data.layer == "profile" and .data.profile == "project/named" and .data.priority == 1' >/dev/null
expect_status 206
"$w2x" values update project-reply edited-injection >/dev/null
pass 'clear 后具名层生效；update 后来源/层不变，正文立即生效'

step 'save 仅导出自有 Rules/Values；整份 apply 也保留注入规则'
"$w2x" rules add own '* statusCode://203' --priority 0 >/dev/null
"$w2x" profile save project/saved >/dev/null
"$w2x" profile show project/saved | jq -e '
  [.data.rules[] | [.name,.priority]] == [["own",0]] and
  [.data.values[] | [.name,.value]] == [["own-reply","from-session"]]' >/dev/null
printf '{}\n' >"$work_dir/empty.json"
"$w2x" rules apply "$work_dir/empty.json" | jq -e '.data.changed and .data.ruleCount == 3' >/dev/null
expect_status 206
"$w2x" rules remove project.named.r >/dev/null
expect_status 201
"$w2x" rules remove project.default.r >/dev/null
expect_status 204
"$w2x" rules remove global.default.r >/dev/null
expect_status 200
pass 'save 排除编辑过的注入项；逐层 remove 后同一 URL 分别命中项目默认、全局默认、真实后端'

step 'm:get && s:2xx 能搜到本次流量，s:50 是 usage / exit 2'
"$w2x" traffic search 'm:get && s:2xx' --limit 50 >"$work_dir/search.json"
jq -e --arg url "$url" '
  [.data[] | select(.itemType == "traffic") | .traffic.selected.summary | select(.url == $url)] as $hits |
  ($hits | length) >= 1 and all($hits[]; .method == "GET" and .status >= 200 and .status <= 299)' "$work_dir/search.json" >/dev/null
bad_exit=0
"$w2x" traffic search 's:50' >"$work_dir/bad.out" 2>"$work_dir/bad.err" || bad_exit=$?
[[ $bad_exit -eq 2 && ! -s "$work_dir/bad.out" ]] || fail 's:50 须 exit 2，stdout 为空'
jq -e '.error.code == "FILTER_SYNTAX_INVALID" and .error.category == "usage" and
  .error.details.field == "status" and .error.details.value == "50" and (.error.details.expected | length > 0)' "$work_dir/bad.err" >/dev/null
pass '完全相等过滤与非法状态码断言通过'

step '--no-default-profile 不自动注入；最后 kill 两个 Session'
[[ ! -e "$HOME/.w2x/go-v1/names/$session_name-control.json" ]] || fail '对照 Session 名已存在'
pending_name="$session_name-control"
control_json="$("$w2x" session new "$pending_name" --no-default-profile --no-global-plugins)"
control_id="$(printf '%s' "$control_json" | jq -er '.data.session.session.id')"
pending_name=""
storages="$storages $(printf '%s' "$control_json" | jq -er '.data.session.durable.storage')"
"$w2x" session status "$control_id" | jq -e '.data.durable | has("profiles") | not' >/dev/null
W2X_SESSION="$control_id" "$w2x" rules list | jq -e '.data == []' >/dev/null
W2X_SESSION="$control_id" "$w2x" values list | jq -e '.data == []' >/dev/null
"$w2x" session kill "$control_id" >/dev/null
control_id=""
"$w2x" session kill "$session_id" >/dev/null
session_id=""
pass '隔离 Session 无注入，两个 Session 均已删除；退出时核对所有权外的状态未变'
