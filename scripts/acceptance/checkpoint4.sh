#!/usr/bin/env bash
# 检查点 4 验收：traffic wait 与 session stats。
#
# 做什么：构建 bin/w2x → w2x setup → 在临时 workspace 里 session new → 起本地 HTTP 服务，然后检查：
#   1. 参数与格式：--new 已删除、显式 JSON、--round、过滤语法错误都在 start 之前报错，stdout 不出帧；
#   2. ready 先于等待：读到 ready 行再发请求；ready 之前发出的同名请求不算，wait 以 timeout 正常结束；
#   3. 交付终态：慢请求等到结束、HTTP 500、上游中途断开都作为结果交付；gzip 响应交付时带解压后的正文；
#   4. --count 2：按结束先后流式输出两条，summary 计数正确；
#   5. 3 个 wait 并行，用 SIGTERM 取消其中一个：被取消的以 CLI_COMMAND_CANCELLED / exit 1 结束，
#      另外两个照常交付；运行中 session stats 能看到 3 个观察者，结束后状态文件都删除；
#   6. timeout 时 summary 带还没结束的目标 ID；运行中启停 Session 规则不打断 wait；
#   7. HTTPS 没解密（客户端不信任证书）时，wait 不把隧道记录当结果，给 TRAFFIC_HTTPS_NOT_DECRYPTED 警告；
#   8. wait 被 kill -9 后，session stats 把它标成 gone；Session stop 让运行中的 wait 以 SESSION_NOT_RUNNING 失败，
#      session kill 让运行中的 wait 失败，并删掉观察者状态文件目录。
# 前后对比：全局 w2 的路径与版本没被改动，本次 Session 没有残留进程。
# 最后打印一组 session stats 采样，只作参考，不是门槛。
#
# 默认使用真实 HOME（状态在 ~/.w2x/go-v1/），设 W2X_CP4_HOME=<目录> 可整体换到临时 HOME 里演练。
# 设 W2X_BIN=<产物路径> 时直接用该产物、不再 make build（用同一个 distribution 产物顺序回归检查点 1–5 时用它，
# 见 docs/acceptance.md）；没设时构建仓库 bin/w2x，行为与以前一致。
# 依赖：go、node、npm（setup 需要）、curl、jq、python3、perl。任何一步不符合预期就退出 1，并尝试 kill 本次 Session。

set -euo pipefail

# 本机常见的 NO_PROXY=127.0.0.1 会让 curl 绕过 -x 直连目标；经代理的请求一律加 --noproxy ''。
via_proxy() { curl -sS --noproxy '' --max-time 15 -x "http://127.0.0.1:$port" "$@"; }
direct() { curl -s --noproxy '*' --max-time 2 "$1"; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
w2x="${W2X_BIN:-$repo_root/bin/w2x}"
session_name="cp4-$(date +%H%M%S)-$RANDOM"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/w2x-cp4.XXXXXX")"
session_id=""
http_pid=""
# 所有后台 wait 的 PID，收尾时逐个确认已退出。
wait_pids=""

if [[ -n "${W2X_CP4_HOME:-}" ]]; then
  mkdir -p "$W2X_CP4_HOME"
  export HOME="$W2X_CP4_HOME"
  export WHISTLE_PATH="$W2X_CP4_HOME/whistle-data"
  echo "演练模式：HOME=$HOME WHISTLE_PATH=$WHISTLE_PATH"
fi

step() { printf '\n==> %s\n' "$*"; }
fail() { printf '\n[失败] %s\n' "$*" >&2; exit 1; }
pass() { printf '    [通过] %s\n' "$*"; }

cleanup() {
  local code=$?
  local pid
  # 只结束本脚本自己启动的 wait 进程（按记录下的 PID）。
  for pid in $wait_pids; do kill -TERM "$pid" 2>/dev/null || true; done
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

# 期望命令失败：检查错误码和退出码，把错误 JSON 留在 $err_json 里供后续断言。
# 观察命令在 start 之前失败时只往 stderr 写一行 error 帧，所以这里合并 stdout 与 stderr。
expect_error() {
  local want="$1" want_exit="$2"
  shift 2
  local got_exit=0
  err_json="$("$w2x" "$@" 2>&1)" || got_exit=$?
  [[ $got_exit -ne 0 ]] || fail "预期 $* 失败（${want}），实际成功：$err_json"
  local got
  got="$(echo "$err_json" | jq -r '.error.code' 2>/dev/null | head -1 || true)"
  [[ "$got" == "$want" ]] || fail "$* 的错误码是 ${got}，预期 ${want}：$err_json"
  [[ $got_exit -eq $want_exit ]] || fail "$* 的退出码是 ${got_exit}，预期 ${want_exit}"
}

# 后台启动一个 wait，stdout/stderr 分别写进 $work_dir/<名字>.out/.err，PID 记进 wait_pid_<名字>。
start_wait() {
  local name="$1"
  shift
  "$w2x" traffic wait "$@" >"$work_dir/$name.out" 2>"$work_dir/$name.err" &
  local pid=$!
  eval "wait_pid_$name=$pid"
  wait_pids="$wait_pids $pid"
}

# 等到 <名字> 的 ready 行出现（最多 15 秒）；进程先退出或超时都算失败。
wait_ready() {
  local name="$1" pid
  eval "pid=\$wait_pid_$name"
  for _ in $(seq 1 150); do
    if grep -q '"itemType":"ready"' "$work_dir/$name.out" 2>/dev/null; then return 0; fi
    kill -0 "$pid" 2>/dev/null || fail "wait $name 在 ready 之前退出：$(cat "$work_dir/$name.out" "$work_dir/$name.err")"
    sleep 0.1
  done
  fail "wait $name 15 秒内没有输出 ready"
}

# 等 <名字> 结束并检查退出码。
finish_wait() {
  local name="$1" want_exit="$2" pid got=0
  eval "pid=\$wait_pid_$name"
  wait "$pid" || got=$?
  [[ $got -eq $want_exit ]] ||
    fail "wait $name 退出码是 ${got}，预期 ${want_exit}：$(cat "$work_dir/$name.out" "$work_dir/$name.err")"
}

# <名字> 输出里的帧类型序列，例如 start,ready,traffic,summary,end。
frame_kinds() {
  jq -r 'if .type == "item" then .data.itemType else .type end' "$work_dir/$1.out" | paste -sd, -
}
wait_items() { jq -c 'select(.type == "item" and .data.itemType == "traffic") | .data' "$work_dir/$1.out"; }
wait_summary() { jq -c 'select(.type == "item" and .data.itemType == "summary") | .data.summary' "$work_dir/$1.out"; }
wait_end() { jq -c 'select(.type == "end")' "$work_dir/$1.out"; }
observers_dir() { echo "$HOME/.w2x/go-v1/runtime/observers/$session_id"; }
stats_json() { "$w2x" session stats "$session_id"; }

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

step "起本地 HTTP 服务（JSON 接口、慢响应、500、gzip、上游中途断开）"
cat > "$work_dir/backend.py" <<'PY'
import gzip, http.server, sys, time, urllib.parse

class Handler(http.server.BaseHTTPRequestHandler):
    def send_plain(self, status, body, extra=None):
        data = body.encode() if isinstance(body, str) else body
        self.send_response(status)
        self.send_header("content-type", "text/plain")
        for key, value in (extra or {}).items():
            self.send_header(key, value)
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        query = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query)
        if self.path.startswith("/__ping"):
            return self.send_plain(200, "pong")
        if self.path.startswith("/slow"):
            time.sleep(int(query.get("ms", ["2000"])[0]) / 1000)
            return self.send_plain(200, "slow-done")
        if self.path.startswith("/status/500"):
            return self.send_plain(500, "internal error")
        if self.path.startswith("/gzip"):
            data = gzip.compress(b"gzip-body-from-backend")
            return self.send_plain(200, data, {"content-encoding": "gzip"})
        if self.path.startswith("/abort"):
            # 先发响应头和一小段正文（声明 8192 字节），随后直接断开：Whistle 记为中断请求。
            self.wfile.write(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 8192\r\n\r\npartial")
            self.wfile.flush()
            self.close_connection = True
            return
        return self.send_plain(200, "hello")

    def log_message(self, *args):
        pass

http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
PY
http_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
python3 "$work_dir/backend.py" "$http_port" >/dev/null 2>&1 &
http_pid=$!
disown "$http_pid" 2>/dev/null || true
base="http://127.0.0.1:$http_port"
for _ in $(seq 1 50); do direct "$base/__ping" >/dev/null && break; sleep 0.1; done
via_proxy -o /dev/null "$base/__ping" || fail "经代理访问本地服务失败"
pass "本地服务就绪，经代理可达"

step "参数与格式：错误都在 start 之前报出"
expect_error CLI_UNKNOWN_OPTION 2 traffic wait 'x' --new
expect_error CLI_FORMAT_UNSUPPORTED 2 traffic wait 'x' --format json
format_exit=0
format_out="$(W2X_FORMAT=json "$w2x" traffic wait 'x' 2>&1)" || format_exit=$?
[[ $format_exit -eq 2 && "$(echo "$format_out" | jq -r '.error.code')" == "CLI_FORMAT_UNSUPPORTED" ]] ||
  fail "W2X_FORMAT=json 应报 CLI_FORMAT_UNSUPPORTED / exit 2：$format_out"
expect_error TRAFFIC_ROUND_UNSUPPORTED 2 traffic wait 'x' --round r1
expect_error CLI_ARGUMENT_INVALID 2 traffic wait 'x' --count 0
syntax_exit=0
syntax_stdout="$("$w2x" traffic wait 's:' 2>"$work_dir/syntax.err")" || syntax_exit=$?
[[ $syntax_exit -eq 2 ]] || fail "过滤语法错误应 exit 2，实际 $syntax_exit"
[[ -z "$syntax_stdout" ]] || fail "start 之前的错误不应往 stdout 写帧：$syntax_stdout"
[[ "$(jq -r '.error.code' "$work_dir/syntax.err")" == "FILTER_SYNTAX_INVALID" ]] ||
  fail "过滤语法错误应报 FILTER_SYNTAX_INVALID：$(cat "$work_dir/syntax.err")"
# 帮助正文会说明「没有 --new」，所以只检查 Flags 列表里没有这个参数。
if "$w2x" traffic wait --help | grep -Eq '^[[:space:]]+(-[a-z], )?--new([[:space:]]|$)'; then
  fail "wait 的参数列表里不应再有 --new"
fi
pass "--new、JSON、--round、--count 0、语法错误都是 usage / exit 2，stdout 没有帧；参数列表里没有 --new"

step "ready 之前发出的请求不算"
via_proxy -o /dev/null "$base/api/login?mark=before"
start_wait before 'mark=before' --timeout 3s
wait_ready before
finish_wait before 0
[[ "$(frame_kinds before)" == "start,ready,summary,end" ]] || fail "帧序列应为 start,ready,summary,end，实际 $(frame_kinds before)"
before_summary="$(wait_summary before)"
[[ "$(echo "$before_summary" | jq -r '.matched')" == "false" && "$(echo "$before_summary" | jq -r '.reason')" == "timeout" ]] ||
  fail "ready 之前的请求不应被匹配：$before_summary"
pass "缓存里已有的同名请求没有被当成结果，wait 以 timeout 正常结束（exit 0）"

step "基本交付：start → ready → traffic → summary → end"
start_wait basic 'api/login?case=basic'
wait_ready basic
ready="$(jq -c 'select(.type == "item" and .data.itemType == "ready") | .data' "$work_dir/basic.out")"
[[ "$(echo "$ready" | jq -r '.sessionId')" == "$session_id" ]] || fail "ready.sessionId 不对：$ready"
[[ "$(echo "$ready" | jq -r '.mode')" == "traffic" ]] || fail "ready.mode 应为 traffic：$ready"
via_proxy -o /dev/null "$base/api/login?case=basic"
finish_wait basic 0
[[ "$(frame_kinds basic)" == "start,ready,traffic,summary,end" ]] || fail "帧序列不对：$(frame_kinds basic)"
[[ "$(jq -r 'select(.type == "start") | .command.dataVersion' "$work_dir/basic.out")" == "2" ]] || fail "traffic.wait 的 dataVersion 应为 2"
item="$(wait_items basic)"
[[ "$(echo "$item" | jq -r '.traffic.selected.summary.status')" == "200" ]] || fail "交付的请求状态应为 200：$item"
[[ "$(echo "$item" | jq -r '.observation.selectionIndex')" == "0" ]] || fail "selectionIndex 应为 0：$item"
[[ "$(echo "$item" | jq -r '.observation.finalFilterResult')" == "true" ]] || fail "finalFilterResult 应为 true：$item"
[[ "$(echo "$item" | jq -r '.traffic.source.observationId')" == "$(echo "$ready" | jq -r '.observationId')" ]] ||
  fail "traffic.source.observationId 应与 ready 一致"
end_frame="$(wait_end basic)"
[[ "$(echo "$end_frame" | jq -r '.ok')" == "true" && "$(echo "$end_frame" | jq -r '.meta.partial')" == "false" &&
  "$(echo "$end_frame" | jq -r '.meta.itemStreamComplete')" == "true" ]] || fail "成功 end 的 meta 不对：$end_frame"
[[ "$(wait_summary basic | jq -r '.matched')" == "true" ]] || fail "summary.matched 应为 true"
pass "ready 先到，请求经代理后交付一条 traffic，summary matched，end 为 partial:false"

step "交付终态：慢请求、HTTP 500、上游中途断开、gzip 正文"
start_wait slow 'slow?case=s1'
wait_ready slow
via_proxy -o /dev/null "$base/slow?case=s1&ms=2000"
finish_wait slow 0
slow_ms="$(wait_items slow | jq -r '.traffic.selected.summary.durationMs')"
[[ "$slow_ms" -ge 1900 ]] || fail "慢请求应等到结束才交付，durationMs=$slow_ms"
start_wait err500 'status/500?case=e1'
wait_ready err500
via_proxy -o /dev/null "$base/status/500?case=e1"
finish_wait err500 0
[[ "$(wait_items err500 | jq -r '.traffic.selected.summary.status')" == "500" ]] || fail "HTTP 500 应作为结果交付"
start_wait abort 'abort/now?case=a1'
wait_ready abort
via_proxy -o /dev/null "$base/abort/now?case=a1" 2>/dev/null || true
finish_wait abort 0
[[ "$(wait_items abort | jq -r '.traffic.state')" == "aborted" ]] || fail "上游中途断开的请求应以 aborted 交付：$(wait_items abort)"
start_wait gzip 'gzip/data?case=g1' --select summary --select res.body
wait_ready gzip
via_proxy -o /dev/null "$base/gzip/data?case=g1"
finish_wait gzip 0
gzip_body="$(wait_items gzip | jq -r '.traffic.selected.response.body.data')"
[[ "$gzip_body" == "gzip-body-from-backend" ]] || fail "gzip 响应交付时应带解压后的正文，实际 [$gzip_body]"
pass "慢请求等到结束（${slow_ms}ms），500 与 aborted 都作为结果交付，gzip 正文完整"

step "--count 2：按结束先后流式输出"
start_wait multi 'multi?case=m1' --count 2
wait_ready multi
via_proxy -o /dev/null "$base/slow/multi?case=m1&kind=slow&ms=1500" &
slow_curl=$!
sleep 0.3
via_proxy -o /dev/null "$base/api/multi?case=m1&kind=fast"
wait "$slow_curl" || true
finish_wait multi 0
[[ "$(wait_items multi | wc -l | tr -d ' ')" == "2" ]] || fail "--count 2 应交付两条：$(frame_kinds multi)"
[[ "$(wait_items multi | head -1 | jq -r '.traffic.selected.summary.url')" == *kind=fast* ]] ||
  fail "先结束的快请求应先输出：$(wait_items multi | jq -r '.traffic.selected.summary.url')"
[[ "$(wait_summary multi | jq -r '.matchedCount')" == "2" ]] || fail "summary.matchedCount 应为 2"
pass "两条按结束先后输出（快请求在前），matchedCount=2"

step "3 个 wait 并行，SIGTERM 取消其中一个"
start_wait parA 'par=A' --timeout 30s
start_wait parB 'par=B' --timeout 30s
start_wait parC 'par=C' --timeout 30s
wait_ready parA
wait_ready parB
wait_ready parC
alive="$(stats_json | jq -r '.data.totals.aliveObservers')"
[[ "$alive" == "3" ]] || fail "运行中 session stats 应看到 3 个观察者，实际 $alive"
kill -TERM "$wait_pid_parB"
finish_wait parB 1
parb_end="$(wait_end parB)"
[[ "$(echo "$parb_end" | jq -r '.error.code')" == "CLI_COMMAND_CANCELLED" ]] || fail "SIGTERM 应以 CLI_COMMAND_CANCELLED 结束：$parb_end"
[[ "$(echo "$parb_end" | jq -r '.meta.itemStreamComplete')" == "false" ]] || fail "取消的 end 应为 itemStreamComplete:false"
via_proxy -o /dev/null "$base/api/x?par=A"
via_proxy -o /dev/null "$base/api/x?par=C"
finish_wait parA 0
finish_wait parC 0
[[ "$(wait_items parA | wc -l | tr -d ' ')" == "1" && "$(wait_items parC | wc -l | tr -d ' ')" == "1" ]] || fail "A 与 C 都应交付一条"
leftover="$(find "$(observers_dir)" -type f 2>/dev/null | wc -l | tr -d ' ')"
[[ "$leftover" == "0" ]] || fail "wait 结束后观察者状态文件应被删除，还剩 $leftover 个"
pass "stats 看到 3 个观察者；B 被 SIGTERM 取消（exit 1），A、C 照常交付；状态文件都已删除"

step "timeout 时带上还没结束的目标；运行中启停规则不打断 wait"
start_wait pending 'slow?case=p1' --timeout 2s
wait_ready pending
via_proxy -o /dev/null "$base/slow?case=p1&ms=5000" &
pending_curl=$!
finish_wait pending 0
pending_summary="$(wait_summary pending)"
[[ "$(echo "$pending_summary" | jq -r '.reason')" == "timeout" ]] || fail "应以 timeout 结束：$pending_summary"
[[ "$(echo "$pending_summary" | jq -r '.pendingTargetIds | length')" -ge 1 ]] || fail "timeout 时应带还没结束的目标 ID：$pending_summary"
wait "$pending_curl" || true
start_wait rules 'mock418?case=r1' --timeout 20s
wait_ready rules
"$w2x" rules add cp4-mock "127.0.0.1:$http_port/mock418 statusCode://418" >/dev/null || fail "rules add 失败"
via_proxy -o /dev/null "$base/mock418?case=r1"
finish_wait rules 0
[[ "$(wait_items rules | jq -r '.traffic.selected.summary.status')" == "418" ]] || fail "规则生效后的请求应以 418 交付"
"$w2x" rules remove cp4-mock >/dev/null || fail "rules remove 失败"
pass "timeout 的 summary 带 pendingTargetIds；wait 期间加规则不打断，命中规则的请求照常交付"

step "HTTPS 没解密：隧道记录不当结果，给警告"
start_wait tls 'd:localhost' --timeout 5s
wait_ready tls
# 客户端不信任 Whistle 根证书，握手失败：Whistle 只留下一条 CONNECT 记录。
curl -sS --noproxy '' --max-time 5 -x "http://127.0.0.1:$port" "https://localhost:$http_port/secure" -o /dev/null 2>/dev/null &&
  fail "未信任证书时 HTTPS 请求不应成功"
finish_wait tls 0
tls_summary="$(wait_summary tls)"
[[ "$(echo "$tls_summary" | jq -r '.matched')" == "false" ]] || fail "隧道记录不应被当成结果：$tls_summary"
[[ "$(echo "$tls_summary" | jq -r '.stats.tunnelsSkipped')" -ge 1 ]] || fail "summary.stats.tunnelsSkipped 应 ≥ 1：$tls_summary"
tls_warning="$(wait_end tls | jq -c '[.warnings[] | select(.code == "TRAFFIC_HTTPS_NOT_DECRYPTED")][0]')"
[[ "$(echo "$tls_warning" | jq -r '.details.host')" == "localhost" ]] || fail "应有 host=localhost 的 TRAFFIC_HTTPS_NOT_DECRYPTED 警告：$(wait_end tls)"
echo "    警告：$(echo "$tls_warning" | jq -c '.details')"
pass "握手失败只留下隧道记录，wait 跳过它并给出 TRAFFIC_HTTPS_NOT_DECRYPTED（host=localhost）"

step "kill -9 留下的状态文件：stats 标为 gone"
start_wait crash 'crash?case=k9' --timeout 60s
wait_ready crash
kill -KILL "$wait_pid_crash"
wait "$wait_pid_crash" 2>/dev/null || true
crash_status="$(stats_json | jq -r '[.data.observers[] | .status] | join(",")')"
[[ "$crash_status" == "gone" ]] || fail "被 kill -9 的观察者应标为 gone，实际 [$crash_status]"
[[ "$(find "$(observers_dir)" -type f | wc -l | tr -d ' ')" == "1" ]] || fail "gone 的状态文件应保留到 session kill"
pass "kill -9 后 stats 显示 gone，状态文件保留，等 session kill 清理"

step "session stats 输出"
stats="$(stats_json)"
echo "$stats" | jq -c '.data.whistle'
[[ "$(echo "$stats" | jq -r '.data.whistle.pid')" -gt 0 ]] || fail "whistle.pid 应大于 0"
[[ "$(echo "$stats" | jq -r '.data.whistle.processCount')" -ge 1 ]] || fail "whistle.processCount 应 ≥ 1"
[[ "$(echo "$stats" | jq -r '.data.whistle.cpu.windowMs')" == "1000" ]] || fail "CPU 采样窗口应为 1000ms"
expect_error CLI_FORMAT_UNSUPPORTED 2 session stats "$session_id" --format ndjson
pass "stats 给出 Whistle 的 PID、进程数、CPU 与 RSS；NDJSON 被拒绝"

step "Session stop 让运行中的 wait 失败"
start_wait stopped 'stop?case=st1' --timeout 30s
wait_ready stopped
"$w2x" session stop "$session_id" >/dev/null || fail "session stop 失败"
finish_wait stopped 1
stopped_end="$(wait_end stopped)"
[[ "$(echo "$stopped_end" | jq -r '.error.code')" == "SESSION_NOT_RUNNING" ]] || fail "stop 后 wait 应以 SESSION_NOT_RUNNING 结束：$stopped_end"
stopped_exit=0
stopped_out="$("$w2x" traffic wait 'x' --timeout 2s 2>&1)" || stopped_exit=$?
[[ $stopped_exit -eq 1 && "$(echo "$stopped_out" | jq -r '.error.code' | head -1)" == "SESSION_NOT_RUNNING" ]] ||
  fail "Session 停止后新的 wait 应在 start 之前报 SESSION_NOT_RUNNING：$stopped_out"
"$w2x" session start "$session_id" >/dev/null || fail "session start 失败"
pass "stop 后运行中的 wait 以 SESSION_NOT_RUNNING / exit 1 结束，新的 wait 在 start 之前被拒绝"

step "开销参考（不作门槛）"
start_wait ref 'never-matches-cp4' --timeout 20s
wait_ready ref
for _ in $(seq 1 100); do via_proxy -o /dev/null "$base/api/noise?n=$RANDOM"; done
sleep 6
stats_json | jq -c '{whistle: .data.whistle, totals: .data.totals}' || true

step "session kill：运行中的 wait 失败，观察者目录被删除"
"$w2x" session kill "$session_id" >/dev/null || fail "session kill 失败"
killed_session="$session_id"
session_id=""
finish_wait ref 1
echo "    wait → $(wait_end ref | jq -r '.error.code')"
[[ ! -e "$HOME/.w2x/go-v1/runtime/observers/$killed_session" ]] || fail "session kill 后观察者目录应被删除"
pass "kill 后运行中的 wait 以失败结束，观察者目录（含 kill -9 留下的文件）已删除"

step "前后对比：全局 w2 状态与残留进程"
[[ "$(global_w2_snapshot)" == "$before_w2" ]] || fail "全局 w2 的路径或版本变了"
for pid in $wait_pids; do
  if kill -0 "$pid" 2>/dev/null; then fail "wait 进程 $pid 还在运行"; fi
done
# 停止流程会先冻结主进程再停子孙，kill 返回时不应再有本次 Session 的进程；给 10 秒余量等进程表刷新。
for _ in $(seq 1 10); do
  pgrep -f -- "$storage" >/dev/null || break
  sleep 1
done
if pgrep -f -- "$storage" >/dev/null; then fail "仍有本次 Session 的进程：$(pgrep -f -- "$storage" | tr '\n' ' ')"; fi
pass "全局 w2 没动，所有 wait 都已退出，本次 Session 没有残留进程"

printf '\n检查点 4 验收全部通过。\n'
