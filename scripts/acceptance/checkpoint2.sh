#!/usr/bin/env bash
# 检查点 2 验收：Rules、Values、Record 与 Round。
#
# 做什么：构建 bin/w2x → w2x setup → 在临时 workspace 里 session new → 起本地 HTTP 服务，全程用 curl 经代理
# 访问，看规则是否真的生效：
#   1. Session 规则 + Value 生效；
#   2. Record 局部规则在 Round 期间优先于 Session 规则，Round 中修改局部规则立即生效，rules reset 恢复；
#   3. Round 期间 Session 规则不能改、rules rebuild 被拒、session stop 被拒并提示 record stop；
#   4. record stop 后回到 Session 规则，record rounds 能看到这一轮；
#   5. Session 停止时修改规则，session start 后生效；
#   6. Whistle 意外退出时 record stop 拒绝并提示 abort，record abort 离线收敛，stop → start 后残留的局部规则已清掉；
#   7. Round 进行中 session kill，回执里有被中止的 Round。
# 前后对比：全局 w2 的路径与版本没被改动，本次 Session 没有残留进程。
#
# 规则一律用单值算子 file://。resBody、reqHeaders 这类 multiMatch 算子命中多份 list 时会按顺序叠加，
# 看不出「局部优先」（见 docs/contracts/whistle-2.10.9-rules.md §4）。
#
# 模拟 Whistle 意外退出时，只对命令行里带本次 Session storage 名的进程发 SIGKILL。storage 名含本次
# Session 的 UUID，不会命中别的 Whistle。
#
# 默认使用真实 HOME（状态在 ~/.w2x/go-v1/），设 W2X_CP2_HOME=<目录> 可整体换到临时 HOME 里演练。
# 设 W2X_BIN=<产物路径> 时直接用该产物、不再 make build（用同一个 distribution 产物顺序回归检查点 1–5 时用它，
# 见 docs/acceptance.md）；没设时构建仓库 bin/w2x，行为与以前一致。
# 依赖：go、node、npm（setup 需要）、curl、jq、python3。任何一步不符合预期就退出 1，并尝试 kill 本次 Session。

set -euo pipefail

# 本机常见的 NO_PROXY=127.0.0.1 会让 curl 绕过 -x 直连目标；经代理的请求一律加 --noproxy ''。
via_proxy() { curl -sS --noproxy '' --max-time 10 -x "http://127.0.0.1:$1" "$2"; }
via_proxy_code() { curl -sS --noproxy '' --max-time 10 -o /dev/null -w '%{http_code}' -x "http://127.0.0.1:$1" "$2"; }
direct() { curl -s --noproxy '*' --max-time 2 "$1"; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
w2x="${W2X_BIN:-$repo_root/bin/w2x}"
session_name="cp2-$(date +%H%M%S)-$RANDOM"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/w2x-cp2.XXXXXX")"
session_id=""
http_pid=""

if [[ -n "${W2X_CP2_HOME:-}" ]]; then
  mkdir -p "$W2X_CP2_HOME"
  export HOME="$W2X_CP2_HOME"
  export WHISTLE_PATH="$W2X_CP2_HOME/whistle-data"
  echo "演练模式：HOME=$HOME WHISTLE_PATH=$WHISTLE_PATH"
fi

step() { printf '\n==> %s\n' "$*"; }
fail() { printf '\n[失败] %s\n' "$*" >&2; exit 1; }
pass() { printf '    [通过] %s\n' "$*"; }

cleanup() {
  local code=$?
  if [[ -n "$http_pid" ]]; then kill "$http_pid" 2>/dev/null || true; fi
  # session_id 只在 kill 成功后清空；只要它还有值，本次 Session 就还在，必须收尾。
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

# 期望命令失败并返回指定错误码；把错误 JSON 留在 $err_json 里供后续断言。
expect_error() {
  local want="$1"
  shift
  if err_json="$("$w2x" "$@" 2>&1)"; then fail "预期 $* 失败（$want），实际成功：$err_json"; fi
  local got
  got="$(echo "$err_json" | jq -r '.error.code' 2>/dev/null || true)"
  [[ "$got" == "$want" ]] || fail "$* 的错误码是 ${got}，预期 ${want}：$err_json"
}

# 断言经代理拿到的响应体。
expect_body() {
  local want="$1" what="$2" got
  got="$(via_proxy "$port" "$url")" || fail "${what}：经代理请求失败"
  [[ "$got" == "$want" ]] || fail "${what}：响应体是 [${got}]，预期 [${want}]"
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

step "w2x setup"
"$w2x" setup >/dev/null || fail "setup 失败"
pass "setup 完成"

step "在临时 workspace 里 session new $session_name"
cd "$work_dir"
# 旧检查点的空基线不受宿主后来配置的 default profile 影响；注入另由 profile.sh 验收。
new_json="$("$w2x" session new "$session_name" --no-global-plugins --no-default-profile)" || fail "session new 失败：$new_json"
session_id="$(echo "$new_json" | jq -r '.data.session.session.id')"
port="$(echo "$new_json" | jq -r '.data.session.durable.currentRun.port')"
storage="$(echo "$new_json" | jq -r '.data.session.durable.storage')"
echo "    id=$session_id port=$port"
pass "Session 已创建并运行"

step "起一个本地 HTTP 服务，确认不加规则时拿到原始内容"
mkdir -p "$work_dir/site"
printf 'origin' > "$work_dir/site/hello.txt"
http_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
python3 -m http.server "$http_port" --bind 127.0.0.1 --directory "$work_dir/site" >/dev/null 2>&1 &
http_pid=$!
disown "$http_pid" 2>/dev/null || true
url="http://127.0.0.1:$http_port/hello.txt"
for _ in $(seq 1 50); do direct "$url" >/dev/null && break; sleep 0.1; done
expect_body origin "不加规则"
pass "经代理拿到原始内容 origin"

step "Session 规则 + Value：file:// 引用 Session Value"
add_json="$("$w2x" values add greeting from-session)" || fail "values add 失败：$add_json"
session_ref="$(echo "$add_json" | jq -r '.data.reference')"
echo "    Value reference：$session_ref"
"$w2x" rules add mock "* file://$session_ref" >/dev/null || fail "rules add 失败"
expect_body from-session "Session 规则"
"$w2x" rules list --format ndjson | jq -c 'select(.type=="item") | .data' || fail "rules list 失败"
pass "Session 规则立即生效，响应体是 from-session"

step "建 Record login，局部规则引用 Record Value"
"$w2x" record create login >/dev/null || fail "record create 失败"
rec_json="$("$w2x" values add greeting from-record --record login)" || fail "Record values add 失败：$rec_json"
record_ref="$(echo "$rec_json" | jq -r '.data.reference')"
"$w2x" rules add login-mock "* file://$record_ref" --record login >/dev/null || fail "Record rules add 失败"
expect_body from-session "Record 未开始 Round"
pass "Record 未开始 Round 时局部规则不生效"

step "record start login：局部规则优先"
start_json="$("$w2x" record start login)" || fail "record start 失败：$start_json"
echo "$start_json" | jq -c '.data | {ready, round: {id: .round.id, sequence: .round.sequence, status: .round.status}}'
[[ "$(echo "$start_json" | jq -r '.data.round.status')" == "active" ]] || fail "record start 后 Round 不是 active"
expect_body from-record "Round 期间"
pass "Round 期间响应体是 from-record，局部规则优先于 Session 规则"

step "Round 中修改局部规则立即生效，rules reset 恢复，Values 不回滚"
"$w2x" values update greeting changed-in-round --record login >/dev/null || fail "Round 中 values update 失败"
expect_body changed-in-round "Round 中改 Record Value"
"$w2x" rules update login-mock '* statusCode://202' --record login >/dev/null || fail "Round 中 rules update 失败"
code="$(via_proxy_code "$port" "$url")"
[[ "$code" == "202" ]] || fail "Round 中改成 statusCode://202 后状态码是 $code"
"$w2x" rules reset --record login >/dev/null || fail "rules reset 失败"
expect_body changed-in-round "rules reset 之后"
pass "改 Value、改规则都立即生效；reset 恢复规则，Value 保持本轮修改"

step "Round 期间：Session 规则不能改，rebuild 被拒，session stop 被拒"
expect_error SESSION_RULES_LOCKED rules update mock '* statusCode://500'
expect_error SESSION_BUSY rules rebuild
expect_error SESSION_ACTIVE_ROUND session stop
echo "$err_json" | jq -c '.error.hints // .hints' | grep -q 'record' || fail "session stop 的提示里没有 record stop：$err_json"
pass "SESSION_RULES_LOCKED、SESSION_BUSY、SESSION_ACTIVE_ROUND（提示 record stop）"

step "record stop login：回到 Session 规则"
stop_json="$("$w2x" record stop login)" || fail "record stop 失败：$stop_json"
echo "$stop_json" | jq -c '.data.round | {status, termination, cleanup}'
[[ "$(echo "$stop_json" | jq -r '.data.round.cleanup.recordRules')" == "verified" ]] || fail "record stop 的 cleanup 不是 verified"
expect_body from-session "record stop 之后"
pass "Round 已结束并读回确认，响应体回到 from-session"

step "session stop 后离线修改 Session Value，session start 后生效"
"$w2x" session stop >/dev/null || fail "session stop 失败"
"$w2x" values update greeting offline-update >/dev/null || fail "离线 values update 失败"
start_json="$("$w2x" session start)" || fail "session start 失败：$start_json"
port="$(echo "$start_json" | jq -r '.data.session.durable.currentRun.port')"
expect_body offline-update "离线修改后 start"
pass "停止期间改的 Value 在 start 后生效"

step "模拟 Whistle 意外退出：record stop 拒绝，record abort 离线收敛"
"$w2x" record start login >/dev/null || fail "第二轮 record start 失败"
expect_body changed-in-round "第二轮 Round 期间"
pids="$(pgrep -f -- "$storage" | tr '\n' ' ')"
[[ -n "${pids// /}" ]] || fail "找不到本次 storage 的进程"
echo "    SIGKILL 本次 Session 的进程：$pids"
# shellcheck disable=SC2086
kill -KILL $pids
for _ in $(seq 1 50); do pgrep -f -- "$storage" >/dev/null || break; sleep 0.1; done
if stop_err="$("$w2x" record stop login 2>&1)"; then fail "Whistle 已退出，record stop 却成功了：$stop_err"; fi
echo "$stop_err" | jq -c '{code: .error.code, hints: (.error.hints // .hints)}'
echo "$stop_err" | grep -q 'abort' || fail "record stop 的错误里没有提示 record abort：$stop_err"
abort_json="$("$w2x" record abort login)" || fail "record abort 失败：$abort_json"
echo "$abort_json" | jq -c '.data.round | {status, termination, cleanup}'
[[ "$(echo "$abort_json" | jq -r '.data.round.cleanup.recordRules')" == "deferred-to-next-start" ]] || fail "离线 abort 的 cleanup 不是 deferred-to-next-start"
"$w2x" session stop >/dev/null || fail "进程消失后 session stop 失败"
start_json="$("$w2x" session start)" || fail "离线 abort 之后 session start 失败：$start_json"
port="$(echo "$start_json" | jq -r '.data.session.durable.currentRun.port')"
expect_body offline-update "离线 abort → stop → start 之后"
pass "abort 记为 deferred-to-next-start，重启后局部规则已清掉，回到 Session 规则"

step "record rounds login：两轮账本"
"$w2x" record rounds login --format ndjson | jq -c 'select(.type=="item") | .data.round | {sequence, status, cause: .termination.cause, cleanup: .cleanup.recordRules}'
rounds="$("$w2x" record rounds login --format ndjson | jq -sc '[.[] | select(.type=="item") | .data.round | [.sequence, .status, .termination.cause, .cleanup.recordRules]]')"
[[ "$rounds" == '[[2,"aborted","user-abort","deferred-to-next-start"],[1,"stopped","stop","verified"]]' ]] || fail "rounds 内容不对：$rounds"
pass "第 1 轮 stopped/verified，第 2 轮 aborted/deferred-to-next-start"

step "Round 进行中 session kill"
"$w2x" record start login >/dev/null || fail "第三轮 record start 失败"
kill_json="$("$w2x" session kill "$session_id")" || fail "session kill 失败：$kill_json"
echo "$kill_json" | jq -c '{changed: .data.changed, abortedRounds: .data.abortedRounds, warnings: [.warnings[]?.code]}'
[[ "$(echo "$kill_json" | jq -r '.data.abortedRounds | length')" == "1" ]] || fail "kill 回执里没有被中止的 Round"
echo "$kill_json" | jq -e '[.warnings[]?.code] | index("SESSION_ACTIVE_ROUND_ABORTED")' >/dev/null || fail "kill 结果里没有 SESSION_ACTIVE_ROUND_ABORTED warning"
session_id=""
pass "kill 中止了进行中的 Round 并永久删除 Session"

step "对比改动前后"
after_w2="$(global_w2_snapshot)"
[[ "$before_w2" == "$after_w2" ]] || fail "全局 w2 变了：之前 [$before_w2] 之后 [$after_w2]"
pass "全局 w2 路径与版本未变"
# stop/kill 之后 Whistle 的 pfork 子进程可能再活 30–45 秒才自己退出（已知限制），这里最多等 60 秒。
for _ in $(seq 1 60); do pgrep -f -- "$storage" >/dev/null || break; sleep 1; done
if pgrep -f -- "$storage" >/dev/null; then fail "kill 60 秒后仍有本次 storage 的进程"; fi
pass "本次 Session 没有残留进程"

printf '\n检查点 2 验收全部通过。\n'
