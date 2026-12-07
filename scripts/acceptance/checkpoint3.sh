#!/usr/bin/env bash
# 检查点 3 验收：traffic search / detail / replay。
#
# 做什么：构建 bin/w2x → w2x setup → 在临时 workspace 里 session new → 起本地 HTTP 服务，用 curl 经代理
# 发一组请求，然后检查：
#   1. search 不带过滤：按时间倒序返回，summary 带扫描计数、source 与 coverage；JSON/NDJSON/text 三种格式；
#   2. 过滤：URL 子串（大小写不敏感，下推给 Whistle 后 scannedCount 变小）、方法、状态码、正文正则、组合，
#      --limit 截断，--select 保序去重；
#   3. 报错：Go 不支持的正则写法、语法错误、未知字段、未知 select、非法 --limit、--round，都是 usage / exit 2；
#   4. 上游中途断开的请求不让 search 失败，记为 aborted；
#   5. detail：默认不带正文，--select res.body 拿到解压后的 gzip 正文；命中 Session 规则时 matchedRules 指向
#      session；找不到 ID 返回 TRAFFIC_NOT_FOUND / exit 1；
#   6. replay：重放后后端真的多收到一次请求且正文一致；--no-wait 只回 ack；--no-wait 与 --select 冲突；
#      带 Content-Encoding 的请求拒绝重放且后端计数不变；重放经过 Session 规则；
#   7. Session 停止后 search 与 replay 都被拒绝，replay 不发出请求。
# 前后对比：全局 w2 的路径与版本没被改动，本次 Session 没有残留进程。
# 最后打印一组 search 耗时与读取字节数，只作参考，不是门槛。
#
# 默认使用真实 HOME（状态在 ~/.w2x/go-v1/），设 W2X_CP3_HOME=<目录> 可整体换到临时 HOME 里演练。
# 设 W2X_BIN=<产物路径> 时直接用该产物、不再 make build（用同一个 distribution 产物顺序回归检查点 1–5 时用它，
# 见 docs/acceptance.md）；没设时构建仓库 bin/w2x，行为与以前一致。
# 依赖：go、node、npm（setup 需要）、curl、jq、python3。任何一步不符合预期就退出 1，并尝试 kill 本次 Session。

set -euo pipefail

# 本机常见的 NO_PROXY=127.0.0.1 会让 curl 绕过 -x 直连目标；经代理的请求一律加 --noproxy ''。
via_proxy() { curl -sS --noproxy '' --max-time 10 -x "http://127.0.0.1:$port" "$@"; }
direct() { curl -s --noproxy '*' --max-time 2 "$1"; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
w2x="${W2X_BIN:-$repo_root/bin/w2x}"
session_name="cp3-$(date +%H%M%S)-$RANDOM"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/w2x-cp3.XXXXXX")"
session_id=""
http_pid=""

if [[ -n "${W2X_CP3_HOME:-}" ]]; then
  mkdir -p "$W2X_CP3_HOME"
  export HOME="$W2X_CP3_HOME"
  export WHISTLE_PATH="$W2X_CP3_HOME/whistle-data"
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

# 期望命令失败：检查错误码和退出码，把错误 JSON 留在 $err_json 里供后续断言。
expect_error() {
  local want="$1" want_exit="$2"
  shift 2
  local got_exit=0
  err_json="$("$w2x" "$@" 2>&1)" || got_exit=$?
  [[ $got_exit -ne 0 ]] || fail "预期 $* 失败（${want}），实际成功：$err_json"
  local got
  got="$(echo "$err_json" | jq -r '.error.code' 2>/dev/null || true)"
  [[ "$got" == "$want" ]] || fail "$* 的错误码是 ${got}，预期 ${want}：$err_json"
  [[ $got_exit -eq $want_exit ]] || fail "$* 的退出码是 ${got_exit}，预期 ${want_exit}"
}

# search 的 traffic item 与 summary。
search_items() { echo "$1" | jq -c '[.data[] | select(.itemType == "traffic") | .traffic]'; }
search_summary() { echo "$1" | jq -c '[.data[] | select(.itemType == "summary")][0].summary'; }
# 按 URL 片段找第一条 traffic ID。
traffic_id_for() {
  "$w2x" traffic search "$1" | jq -r '[.data[] | select(.itemType == "traffic")][0].traffic.trafficId'
}
backend_count() { direct "http://127.0.0.1:$http_port/__count"; }
# 墙钟毫秒，只用于开销参考；bash 3.2 没有 EPOCHREALTIME。
now_ms() { perl -MTime::HiRes=time -e 'printf "%d\n", time() * 1000'; }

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

step "起本地 HTTP 服务（JSON 接口、500、gzip 响应、上游中途断开、POST 回显计数）"
cat > "$work_dir/backend.py" <<'PY'
import gzip, http.server, json, sys

count = {"post": 0}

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
        if self.path.startswith("/__count"):
            return self.send_plain(200, str(count["post"]))
        if self.path.startswith("/api/Login"):
            data = json.dumps({"code": 0, "user": "alice"}).encode()
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(data)))
            self.end_headers()
            return self.wfile.write(data)
        if self.path.startswith("/api/broken"):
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

    def do_POST(self):
        length = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(length)
        count["post"] += 1
        return self.send_plain(200, "echo:" + body.decode("latin-1"))

    def log_message(self, *args):
        pass

http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
PY
http_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
python3 "$work_dir/backend.py" "$http_port" >/dev/null 2>&1 &
http_pid=$!
disown "$http_pid" 2>/dev/null || true
base="http://127.0.0.1:$http_port"
for _ in $(seq 1 50); do direct "$base/__count" >/dev/null && break; sleep 0.1; done

via_proxy -o /dev/null "$base/api/Login?case=1"
via_proxy -o /dev/null "$base/api/broken"
via_proxy -o /dev/null "$base/gzip/data"
via_proxy -o /dev/null "$base/abort/now" 2>/dev/null || true
via_proxy -o /dev/null -X POST -d 'hello-replay' "$base/echo"
[[ "$(backend_count)" == "1" ]] || fail "后端 POST 计数应为 1"
pass "5 条请求已经过代理（其中一条上游中途断开）"

step "search 不带过滤：倒序、summary、source、dataVersion"
all_json="$("$w2x" traffic search)" || fail "search 失败：$all_json"
[[ "$(echo "$all_json" | jq -r '.command.dataVersion')" == "2" ]] || fail "traffic.search 的 dataVersion 应为 2"
items="$(search_items "$all_json")"
summary="$(search_summary "$all_json")"
echo "$summary" | jq -c '{scannedCount, matchedCount, returnedCount, truncated, readBytes, coverage: .source.coverage}'
[[ "$(echo "$items" | jq '[.[].selected.summary.startedAt] == ([.[].selected.summary.startedAt] | sort | reverse)')" == "true" ]] ||
  fail "search 结果没有按 startedAt 倒序"
[[ "$(echo "$summary" | jq -r '.source.kind')" == "whistle-cache" ]] || fail "source.kind 应为 whistle-cache"
[[ "$(echo "$summary" | jq -r '.source.coverage.scope')" == "retained-cache" ]] || fail "coverage.scope 应为 retained-cache"
all_scanned="$(echo "$summary" | jq -r '.scannedCount')"
[[ "$(echo "$items" | jq 'length')" -ge 5 ]] || fail "至少应返回 5 条"
"$w2x" traffic search --format ndjson | jq -s -e '.[0].type == "start" and .[-1].type == "end"' >/dev/null ||
  fail "NDJSON 应以 start 开头、end 结尾"
# 先存下输出再匹配：grep -q 提前退出会让 w2x 收到 SIGPIPE，在 pipefail 下变成假失败。
text_out="$("$w2x" traffic search --format text)" || fail "text 格式 search 失败"
[[ "$text_out" == *$'\n'"Traffic: "* || "$text_out" == "Traffic: "* ]] || fail "text 格式应有 Traffic: 行"
pass "倒序返回 $(echo "$items" | jq 'length') 条，scannedCount=${all_scanned}，三种格式都正常"

step "过滤"
login_json="$("$w2x" traffic search 'api/login')"
login_summary="$(search_summary "$login_json")"
[[ "$(echo "$login_summary" | jq -r '.matchedCount')" == "1" ]] || fail "URL 子串 api/login 应大小写不敏感地命中 /api/Login"
[[ "$(echo "$login_summary" | jq -r '.pushdown.applied')" == "true" ]] || fail "URL 子串应下推给 Whistle"
[[ "$(echo "$login_summary" | jq -r '.scannedCount')" -lt "$all_scanned" ]] || fail "下推后 scannedCount 应小于全量扫描"
pass "URL 子串大小写不敏感，下推后 scannedCount=$(echo "$login_summary" | jq -r '.scannedCount')（全量 ${all_scanned}）"
[[ "$("$w2x" traffic search 'm:post' | jq -r '[.data[] | select(.itemType=="traffic")] | length')" == "1" ]] || fail "m:post 应命中 1 条"
[[ "$("$w2x" traffic search 's:500' | jq -r '[.data[] | select(.itemType=="traffic")][0].traffic.selected.summary.url')" == *"/api/broken" ]] ||
  fail "s:500 应命中 /api/broken"
regex_json="$("$w2x" traffic search 'resB:/"code":\s*0/')"
[[ "$(search_summary "$regex_json" | jq -r '.matchedCount')" == "1" ]] || fail "resB 正则应命中 JSON 接口"
[[ "$("$w2x" traffic search 's:500 || m:post' | jq -r '[.data[] | select(.itemType=="traffic")] | length')" == "2" ]] ||
  fail "s:500 || m:post 应命中 2 条"
limited="$("$w2x" traffic search --limit 1)"
[[ "$(search_summary "$limited" | jq -r '.truncated')" == "true" ]] || fail "--limit 1 时 truncated 应为 true"
selected_keys="$("$w2x" traffic search 'm:post' --select url --select summary --select url |
  jq -c '[.data[] | select(.itemType=="traffic")][0].traffic.selected | keys')"
# selected 是固定形状的对象，JSON 键序不随 --select 顺序变化（见 traffic-model.md §9），这里只看去重后的字段集合。
[[ "$selected_keys" == '["summary","url"]' ]] || fail "--select 应去重并只返回所选字段，实际 ${selected_keys}"
pass "方法、状态码、正文正则、|| 组合、--limit 截断、--select 去重都符合预期"

step "报错：usage 错误都是 exit 2，并且先于读取 Whistle"
expect_error FILTER_REGEX_UNSUPPORTED 2 traffic search '/(?=x)/'
echo "    lookahead → $(echo "$err_json" | jq -c '.error.details')"
expect_error FILTER_REGEX_UNSUPPORTED 2 traffic search 'resB:/(a)\1/'
expect_error FILTER_SYNTAX_INVALID 2 traffic search 'resB:/a/g'
expect_error FILTER_FIELD_UNKNOWN 2 traffic search 'x:abc'
expect_error PROJECTION_FIELD_UNKNOWN 2 traffic search --select nope
for bad in 0 501 01 abc; do expect_error CLI_ARGUMENT_INVALID 2 traffic search --limit "$bad"; done
round_id="11111111-1111-4111-8111-111111111111"
expect_error TRAFFIC_ROUND_UNSUPPORTED 2 traffic search --round "$round_id"
expect_error TRAFFIC_ROUND_UNSUPPORTED 2 traffic detail some-id --round "$round_id"
expect_error TRAFFIC_ROUND_UNSUPPORTED 2 traffic replay some-id --round "$round_id"
pass "不支持的正则、语法错误、未知字段、未知 select、非法 --limit、--round 都按 usage 报错"

step "上游中途断开的请求"
abort_state="$("$w2x" traffic search 'abort/now' | jq -r '[.data[] | select(.itemType=="traffic")][0].traffic.state')"
[[ "$abort_state" == "aborted" ]] || fail "中途断开的请求 state 应为 aborted，实际 $abort_state"
pass "search 正常完成，中断请求记为 aborted"

step "detail：默认投影、gzip 正文、规则归属、找不到"
gzip_id="$(traffic_id_for 'gzip/data')"
default_keys="$("$w2x" traffic detail "$gzip_id" | jq -c '.data.selected | keys_unsorted')"
echo "    默认投影：$default_keys"
[[ "$default_keys" != *body* ]] || fail "detail 默认不应带正文"
gzip_body="$("$w2x" traffic detail "$gzip_id" --select res.body | jq -r '.data.selected.response.body.data')"
[[ "$gzip_body" == "gzip-body-from-backend" ]] || fail "--select res.body 应返回解压后的正文，实际 [$gzip_body]"
"$w2x" rules add mock418 "127.0.0.1:$http_port/mock statusCode://418" >/dev/null || fail "rules add 失败"
mock_code="$(via_proxy -o /dev/null -w '%{http_code}' "$base/mock/one")"
[[ "$mock_code" == "418" ]] || fail "Session 规则应让 /mock 返回 418，实际 $mock_code"
mock_id="$(traffic_id_for 'mock/one')"
mock_rule="$("$w2x" traffic detail "$mock_id" --select rules | jq -c '[.data.selected.matchedRules[] | select(.raw != null and (.raw | contains("statusCode://418")))][0]')"
echo "    命中规则：$mock_rule"
[[ "$(echo "$mock_rule" | jq -r '.scope')" == "session" ]] || fail "命中的规则应属于 session"
expect_error TRAFFIC_NOT_FOUND 1 traffic detail 1793900000000-999
pass "默认不带正文，gzip 正文已解压，matchedRules 指向 session，找不到返回 TRAFFIC_NOT_FOUND"

step "replay：真的重发、--no-wait、参数冲突、Content-Encoding 拒绝、经过 Session 规则"
echo_id="$(traffic_id_for '/echo')"
replay_json="$("$w2x" traffic replay "$echo_id")" || fail "replay 失败：$replay_json"
echo "$replay_json" | jq -c '.data | {mode, statusCode, request, body: .response.body.data}'
[[ "$(echo "$replay_json" | jq -r '.data.response.body.data')" == "echo:hello-replay" ]] || fail "重放的响应正文应为 echo:hello-replay"
[[ "$(backend_count)" == "2" ]] || fail "重放后后端 POST 计数应为 2"
"$w2x" traffic replay "$echo_id" --no-wait | jq -e '.data.mode == "no-wait" and .data.dispatched == true' >/dev/null || fail "--no-wait 应只返回 ack"
for _ in $(seq 1 50); do [[ "$(backend_count)" == "3" ]] && break; sleep 0.1; done
[[ "$(backend_count)" == "3" ]] || fail "--no-wait 后后端 POST 计数应为 3"
expect_error REPLAY_SELECT_REQUIRES_WAIT 2 traffic replay "$echo_id" --no-wait --select summary
printf 'zipped' | gzip > "$work_dir/body.gz"
via_proxy -o /dev/null -X POST -H 'content-encoding: gzip' --data-binary "@$work_dir/body.gz" "$base/encoded"
encoded_id="$(traffic_id_for '/encoded')"
count_before="$(backend_count)"
expect_error TRAFFIC_SOURCE_INCOMPLETE 1 traffic replay "$encoded_id"
[[ "$(echo "$err_json" | jq -r '.error.details.reason')" == "request-content-encoded" ]] || fail "拒绝原因应为 request-content-encoded"
[[ "$(backend_count)" == "$count_before" ]] || fail "被拒绝的重放不应发出请求"
"$w2x" rules add mock-echo "127.0.0.1:$http_port/echo statusCode://418" >/dev/null || fail "rules add 失败"
[[ "$("$w2x" traffic replay "$echo_id" | jq -r '.data.statusCode')" == "418" ]] || fail "重放应经过 Session 规则拿到 418"
pass "重放发出真实请求，--no-wait 只回 ack，Content-Encoding 拒绝且没发请求，重放经过 Session 规则"

step "Session 停止后 search 与 replay 被拒绝"
"$w2x" session stop "$session_id" >/dev/null || fail "session stop 失败"
count_before="$(backend_count)"
stopped_out="$("$w2x" traffic search 2>&1)" && fail "Session 停止后 search 应失败：$stopped_out"
echo "    search → $(echo "$stopped_out" | jq -r '.error.code')"
replay_out="$("$w2x" traffic replay "$echo_id" 2>&1)" && fail "Session 停止后 replay 应失败：$replay_out"
echo "    replay → $(echo "$replay_out" | jq -r '.error.code')"
[[ "$(backend_count)" == "$count_before" ]] || fail "Session 停止后 replay 不应发出请求"
expect_error FILTER_REGEX_UNSUPPORTED 2 traffic search '/(?=x)/'
pass "停止后 search 与 replay 都被拒绝，没有发出请求；usage 错误仍先于准入报出"

step "开销参考（不作门槛）"
"$w2x" session start "$session_id" >/dev/null || fail "session start 失败"
for _ in $(seq 1 200); do via_proxy -o /dev/null "$base/api/Login?n=$RANDOM"; done
for filter in '' 'api/login' 'resB:/"user":\s*"alice"/'; do
  start_ms="$(now_ms)"
  # 不过滤时不传参数：空字符串本身是非法过滤式。
  if [[ -n "$filter" ]]; then out="$("$w2x" traffic search "$filter" --limit 1)"; else out="$("$w2x" traffic search --limit 1)"; fi
  end_ms="$(now_ms)"
  printf '    %-28s %5d ms  %s\n' "${filter:-（不过滤）}" $((end_ms - start_ms)) \
    "$(search_summary "$out" | jq -c '{scannedCount, readBytes, pushdown: .pushdown.applied}')"
done

step "kill 本次 Session"
"$w2x" session kill "$session_id" >/dev/null || fail "session kill 失败"
session_id=""
pass "Session 已删除"

step "前后对比：全局 w2 状态与残留进程"
[[ "$(global_w2_snapshot)" == "$before_w2" ]] || fail "全局 w2 的路径或版本变了"
# stop/kill 之后，快照之后才 fork 的 pfork 子进程还会存活 30–45 秒后自行退出，所以这里等最多 60 秒。
for _ in $(seq 1 60); do
  pgrep -f -- "$storage" >/dev/null || break
  sleep 1
done
if pgrep -f -- "$storage" >/dev/null; then fail "仍有本次 Session 的进程：$(pgrep -f -- "$storage" | tr '\n' ' ')"; fi
pass "全局 w2 没动，本次 Session 没有残留进程"

printf '\n检查点 3 验收全部通过。\n'
