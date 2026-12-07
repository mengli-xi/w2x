#!/usr/bin/env bash
# 检查点 5 验收：flavor、skills get、personal feedback 与正则专项统计、Session 诊断日志与锁排队。
#
# 做什么：
#   A. 把两种产物编到本脚本自己的临时目录（不覆盖仓库 bin/），用 go version -m 核对实际编入的 build tag；
#      --version：distribution 只打版本号，personal 带 " (personal)"（flavor.md §1–§3、ADR 0020 R37）。
#   B. 帮助与命令面：两版都有 skills，只有 personal 有 feedback；distribution 调用 feedback 是未注册命令
#      （usage、exit 2、stdout 为空、不建 personal 目录），产物里也搜不到 personal 覆盖层的标记串
#      （flavor.md §5–§6、ADR 0020「工程默认」）。
#   C. skills get：两版各读全部 reference，正文与仓库文件逐字节一致；personal 的 SKILL.md 末尾按嵌入规则
#      多出覆盖层一节；distribution 读 references/feedback.md 与读不存在的文档，错误除回显的文件名外逐字相同
#      （COMMANDS §1.4、flavor.md §7）。
#   D. personal feedback：临时 HOME 下，无 Session、无 Whistle 也能提交；带 command/impact 成功；负向
#      （非法 JSON、重复 key、未知字段、缺 summary、type 不在枚举、超过 16 KiB）都是 usage/exit 2 且不落盘；
#      5 个进程同时提交得到 5 个不同 ID 与 5 个文件；目录 0700、文件 0600
#      （feedback.md §1–§5、ADR 0020 R38/R44）。
#   E. personal 正则专项统计：临时 HOME 下不需要 Whistle（正则编译早于 Session 解析），一条带正则的 search、
#      一条不支持的正则、一条不带正则的过滤式各写一行且字段正确，记录里搜不到过滤式原文与正则源码；
#      distribution 不产生统计文件（personal-regex-stats.md §1–§4、ADR 0020 R39）。
#   F. 真实 Whistle（默认真实 HOME，设 W2X_CP5_HOME 可换临时 HOME）：session new → 几条命令后
#      diagnostics/events.ndjson 有对应行（字段与顺序同 diagnostics.md §3，两版各写一条）→ session stop 后仍在
#      → 同一 Session 上 3 个并发 rules add 全部成功（ADR 0020 R44）→ session kill 后整个 Session 目录不在
#      （diagnostics.md §5）。
# 前后对比：全局 w2 的路径与版本没被改动，本次 Session 没有残留进程
# （只按本次 storage 名与自己记下的 PID 检查，不做任何按命令行宽模式匹配的 kill）。
#
# A–E 节始终只用自己的临时 HOME，不碰真实的 ~/.w2x、~/.WhistleAppData 或 personal 反馈目录；F 节沿用检查点
# 1–4 的 HOME 约定。设 W2X_BIN=<distribution 产物> 时直接用它、不再 make build（personal 产物仍然编到本
# 脚本的临时目录），顺序回归检查点 1–5 的用法见 docs/acceptance.md。
# 依赖：go、jq、grep、cmp；F 节还需要 node、npm 与真实 Whistle（setup 会安装）。
# 任何一步不符合预期就退出 1，并在退出时尽力 kill 本次 Session。

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# macOS 的 TMPDIR 以 / 结尾；直接拼接会得到 `T//w2x-cp5…`，而 w2x 回执里的路径是规范化的，后面的逐字比对会失败。
tmp_root="${TMPDIR:-/tmp}"
work_dir="$(mktemp -d "${tmp_root%/}/w2x-cp5.XXXXXX")"
bin_dir="$work_dir/bin"
ambient_home="$HOME"
session_name="cp5-$(date +%H%M%S)-$RANDOM"
session_id=""
storage_name=""

# 调用方环境里的 Session 选择与输出格式会改变断言基准（例如 W2X_FORMAT=text 会让所有输出不再是 JSON）。
# 验收脚本自己决定这两个前提，不用外部残留值。
unset W2X_SESSION || true
unset W2X_FORMAT || true

if [[ -n "${W2X_CP5_HOME:-}" ]]; then
  echo "演练模式：F 节使用 HOME=$W2X_CP5_HOME WHISTLE_PATH=$W2X_CP5_HOME/whistle-data"
fi

step() { printf '\n==> %s\n' "$*"; }
fail() { printf '\n[失败] %s\n' "$*" >&2; exit 1; }
pass() { printf '    [通过] %s\n' "$*"; }

cleanup() {
  local code=$?
  # session_id 只在 kill 成功后清空；只要它还有值，本次 Session 就还在，必须收尾。
  # 只按 UUID 调 w2x session kill（它自己走 internal/whistle/proc 的 stop 路径），不按模式杀进程。
  if [[ -n "$session_id" ]]; then
    [[ $code -ne 0 ]] || code=1
    echo "清理：kill 本次 Session $session_id"
    "$w2x" session kill "$session_id" >/dev/null 2>&1 || echo "清理失败，请手动执行：$w2x session kill $session_id"
  fi
  cd /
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

# 目录/文件权限；macOS 与 Linux 的 stat 语法不同，F 节之外的断言都只依赖这一个入口。
file_mode() {
  case "$(uname -s)" in
    Darwin) stat -f '%Lp' "$1" ;;
    *) stat -c '%a' "$1" ;;
  esac
}

# 统计 feedback 目录里的普通文件数，用来证明负向输入一条都没落盘。
# 目录还不存在（第一条反馈之前）也算 0：find 的失败要在管道里吞掉，否则 pipefail 会让赋值直接失败。
feedback_file_count() {
  { find "${1:-$HOME/.w2x/go-v1/personal/feedback}" -type f 2>/dev/null || true; } | wc -l | tr -d ' '
}

# 诊断事件断言：把一行 JSON 的 jq 取值与期望值比较，失败时回显整行（diagnostics.md §3 的字段语义）。
diag_eq() {
  local line="$1" expr="$2" want="$3" got
  got="$(printf '%s' "$line" | jq -r "$expr")" || fail "诊断事件不是合法 JSON：$line"
  [[ "$got" == "$want" ]] || fail "诊断事件的 $expr 是 [$got]，预期 [$want]：$line"
}

# 在指定 HOME 下跑一条 traffic search：退出码留在 $run_exit，stdout/stderr 落在 <prefix>.out/.err。
# 用 env 前缀而不是改脚本的 HOME，避免把不同 flavor 的统计文件写进同一个 HOME。
run_search() {
  local home="$1" bin="$2" filter="$3" prefix="$4"
  run_exit=0
  HOME="$home" W2X_SESSION="$ghost_session" "$bin" traffic search "$filter" >"$prefix.out" 2>"$prefix.err" || run_exit=$?
}

step "记录改动前的全局 w2 状态"
command -v go >/dev/null || fail "找不到 go，先把 Go 的 bin 目录加进 PATH"
before_w2="$(HOME="$ambient_home" global_w2_snapshot)"
echo "$before_w2"

step "构建两种产物到 ${bin_dir}（不覆盖仓库 bin/）"
mkdir -p "$bin_dir"
dist="${W2X_BIN:-$bin_dir/w2x}"
# F 节用 distribution 产物跑 Session 生命周期与诊断日志（W2X_BIN 覆盖的就是它）；personal 产物只用于
# flavor 差异、覆盖层与临时 HOME 的 personal 验收。
w2x="$dist"
pers="$bin_dir/w2x-personal"
if [[ -n "${W2X_BIN:-}" ]]; then
  [[ -x "$dist" ]] || fail "W2X_BIN=$dist 不是可执行文件"
  echo "    distribution 用 W2X_BIN=${dist}，跳过 make build"
else
  (cd "$repo_root" && make build BIN_DIR="$bin_dir" >/dev/null)
fi
(cd "$repo_root" && make build-personal BIN_DIR="$bin_dir" >/dev/null)
pass "两种产物已生成：${dist}、${pers}"

step "go version -m 核对 build tag（flavor.md §2）"
GOFLAGS= go version -m "$dist" >"$work_dir/dist.buildinfo"
GOFLAGS= go version -m "$pers" >"$work_dir/pers.buildinfo"
dist_tags="$(sed -n 's/^[[:space:]]*build[[:space:]]-tags=//p' "$work_dir/dist.buildinfo" | tr ',' ' ' | tr -d '"')"
pers_tags="$(sed -n 's/^[[:space:]]*build[[:space:]]-tags=//p' "$work_dir/pers.buildinfo" | tr ',' ' ' | tr -d '"')"
echo "    distribution tags: [${dist_tags}]"
echo "    personal tags:     [${pers_tags}]"
case " ${dist_tags} " in
  *" personal "*) fail "distribution 产物带了 personal tag：${dist_tags}" ;;
esac
case " ${pers_tags} " in
  *" personal "*) ;;
  *) fail "personal 产物缺 personal tag：${pers_tags}" ;;
esac
pass "tag 与文件名约定一致"

step "--version：distribution 只打版本号，personal 带 (personal)（flavor.md §3、R37）"
dist_version="$("$dist" --version)" || fail "distribution --version 失败"
pers_version="$("$pers" --version)" || fail "personal --version 失败"
printf '    distribution: %s\n    personal:     %s\n' "$dist_version" "$pers_version"
[[ -n "$dist_version" ]] || fail "--version 输出为空"
case "$dist_version" in
  *$'\n'*) fail "distribution --version 应只输出一行：[$dist_version]" ;;
  *personal*) fail "distribution --version 里出现了 personal 标记：[${dist_version}]" ;;
esac
[[ "$pers_version" == "${dist_version} (personal)" ]] ||
  fail "personal --version 应是 [${dist_version} (personal)]，实际 [${pers_version}]"
personal_version="$dist_version"
pass "两版版本号相同，personal 只多出 ' (personal)' 后缀"

step "帮助：两版都有 skills，只有 personal 有 feedback（flavor.md §6）"
"$dist" --help >"$work_dir/dist-help.txt"
"$pers" --help >"$work_dir/pers-help.txt"
grep -Eq '^[[:space:]]+skills[[:space:]]' "$work_dir/dist-help.txt" || fail "distribution 帮助里没有 skills"
grep -Eq '^[[:space:]]+skills[[:space:]]' "$work_dir/pers-help.txt" || fail "personal 帮助里没有 skills"
grep -Eq '^[[:space:]]+feedback([[:space:]]|$)' "$work_dir/pers-help.txt" || fail "personal 帮助里没有 feedback"
if grep -Eq '^[[:space:]]+feedback([[:space:]]|$)' "$work_dir/dist-help.txt"; then
  fail "distribution 帮助里出现了 feedback（personal 专属命令不能只隐藏帮助）"
fi
pass "skills 两版都有，feedback 只在 personal"

step "distribution 负向：feedback 未注册、stdout 为空、不建 personal 目录（COMMANDS §1.5）"
export HOME="$work_dir/home"
mkdir -p "$HOME"
neg_exit=0
printf '{"type":"problem","summary":"a","expected":"b","actual":"c"}' |
  "$dist" feedback --file - >"$work_dir/neg.out" 2>"$work_dir/neg.err" || neg_exit=$?
[[ $neg_exit -eq 2 ]] || fail "distribution 的 feedback --file - 应 exit 2，实际 ${neg_exit}"
[[ ! -s "$work_dir/neg.out" ]] || fail "distribution 的 feedback 不应往 stdout 写东西：$(cat "$work_dir/neg.out")"
[[ "$(jq -r '.error.category' "$work_dir/neg.err")" == "usage" ]] ||
  fail "distribution 的 feedback 应是 usage 错误：$(cat "$work_dir/neg.err")"
[[ "$(jq -r '.error.code' "$work_dir/neg.err")" == "CLI_UNKNOWN_OPTION" ]] ||
  fail "distribution 的 feedback --file 应是未注册命令/选项：$(cat "$work_dir/neg.err")"
neg2_exit=0
"$dist" feedback >"$work_dir/neg2.out" 2>"$work_dir/neg2.err" || neg2_exit=$?
[[ $neg2_exit -eq 2 && ! -s "$work_dir/neg2.out" ]] || fail "distribution 的 feedback 应 exit 2 且 stdout 为空"
[[ "$(jq -r '.error.code' "$work_dir/neg2.err")" == "CLI_UNKNOWN_COMMAND" ]] ||
  fail "distribution 的 feedback 应是未注册命令：$(cat "$work_dir/neg2.err")"
[[ ! -e "$HOME/.w2x/go-v1/personal" ]] || fail "distribution 创建了 personal 目录"
# 标记串来自 skills/personal/use-w2x/SKILL.append.md；先证明 personal 产物里确实有它，负向断言才不是空转。
marker='W2X_PERSONAL_SKILL_OVERLAY_PROBE_9C41E7'
grep -qF -e "$marker" "$pers" || fail "personal 产物里找不到覆盖层标记串，distribution 的字节搜索会退化成永远通过"
if grep -qF -e "$marker" "$dist"; then fail "distribution 产物里出现了 personal 覆盖层的标记串"; fi
pass "feedback 是未注册命令（usage/exit 2、stdout 为空），没有 personal 目录，产物里也没有覆盖层字节"

step "skills get：两版读全部 reference，与仓库文件逐字节一致（COMMANDS §1.4、flavor.md §7）"
expected_common="$repo_root/skills/use-w2x"
expected_personal="$repo_root/skills/personal/use-w2x"
"$dist" skills get --format text >"$work_dir/dist-skill.md" || fail "distribution 读 SKILL.md 失败"
cmp -s "$work_dir/dist-skill.md" "$expected_common/SKILL.md" ||
  fail "distribution 的 SKILL.md 与 skills/use-w2x/SKILL.md 不一致"
# personal 的 SKILL.md = 公共正文去掉末尾换行 + 一个空行 + 覆盖层追加节（skills/embed.go 的 appendSection）。
# bash 的命令替换会去掉末尾换行，正好是 appendSection 的 TrimRight；追加节开头若有空行按 TrimLeft 去掉。
merge_base="$(cat "$expected_common/SKILL.md")"
merge_append="$(cat "$expected_personal/SKILL.append.md")"
while [[ "$merge_append" == $'\n'* ]]; do merge_append="${merge_append#$'\n'}"; done
printf '%s\n\n%s\n' "$merge_base" "$merge_append" >"$work_dir/pers-skill.expected"
"$pers" skills get --format text >"$work_dir/pers-skill.md" || fail "personal 读 SKILL.md 失败"
cmp -s "$work_dir/pers-skill.md" "$work_dir/pers-skill.expected" ||
  fail "personal 的 SKILL.md 不是「公共正文 + 空行 + 覆盖层追加节」的合并结果"

# 逐个 reference：公共正文对 skills/use-w2x/，personal 新增文件对 skills/personal/use-w2x/。
check_skills() {
  local bin="$1" label="$2" list="$work_dir/$2-references.txt" ref src
  "$bin" skills get >"$work_dir/$label-skill.json" || fail "$label 的 skills get 失败"
  [[ "$(jq -r '.data.skill' "$work_dir/$label-skill.json")" == "use-w2x" ]] ||
    fail "$label 的 data.skill 不是 use-w2x"
  [[ "$(jq -r '.data.file' "$work_dir/$label-skill.json")" == "SKILL.md" ]] ||
    fail "$label 的默认文件不是 SKILL.md"
  jq -r '.data.references[]' "$work_dir/$label-skill.json" >"$list"
  [[ -s "$list" ]] || fail "$label 的 data.references 为空"
  while IFS= read -r ref; do
    case "$ref" in
      references/*.md) ;;
      *) fail "$label 的 reference 不是 references/*.md：$ref" ;;
    esac
    if [[ -f "$expected_common/$ref" ]]; then
      src="$expected_common/$ref"
    elif [[ -f "$expected_personal/$ref" ]]; then
      src="$expected_personal/$ref"
    else
      fail "$label 的 reference $ref 在仓库里找不到对应文件"
    fi
    "$bin" skills get --file "$ref" --format text >"$work_dir/$label-ref.md" ||
      fail "$label 读不了 $ref"
    cmp -s "$work_dir/$label-ref.md" "$src" || fail "$label 的 $ref 与 $src 不一致"
  done <"$list"
  echo "    ${label}：$(wc -l <"$list" | tr -d ' ') 份 reference 逐字节一致"
}

check_skills "$dist" dist
check_skills "$pers" pers
if jq -e '.data.references | index("references/feedback.md")' "$work_dir/dist-skill.json" >/dev/null; then
  fail "distribution 的 references 里出现了 references/feedback.md"
fi
jq -e '.data.references | index("references/feedback.md")' "$work_dir/pers-skill.json" >/dev/null ||
  fail "personal 的 references 里没有 references/feedback.md"
pass "两版全部 reference 与仓库正文一致；feedback reference 只在 personal"

step "distribution 读 personal 文档与读不存在的文档：除文件名外错误逐字相同"
fb_read_exit=0
"$dist" skills get --file references/feedback.md >"$work_dir/dist-fb.out" 2>"$work_dir/dist-fb.err" || fb_read_exit=$?
missing_exit=0
"$dist" skills get --file references/missing.md >"$work_dir/dist-missing.out" 2>"$work_dir/dist-missing.err" || missing_exit=$?
[[ $fb_read_exit -eq 1 && $missing_exit -eq 1 ]] ||
  fail "distribution 读不存在的文档应 exit 1，实际 ${fb_read_exit}/${missing_exit}"
[[ ! -s "$work_dir/dist-fb.out" && ! -s "$work_dir/dist-missing.out" ]] || fail "错误不应写 stdout"
[[ "$(jq -r '.error.code' "$work_dir/dist-fb.err")" == "SKILL_READ_FAILED" ]] ||
  fail "读 personal 文档的错误码不是 SKILL_READ_FAILED：$(cat "$work_dir/dist-fb.err")"
[[ "$(jq -r '.error.details.reasonCode' "$work_dir/dist-missing.err")" == "ENOENT" ]] ||
  fail "读不存在的文档应给 reasonCode=ENOENT：$(cat "$work_dir/dist-missing.err")"
[[ "$(jq -r '.error.details.file' "$work_dir/dist-fb.err")" == "references/feedback.md" ]] ||
  fail "错误里回显的文件名不是请求的路径"
jq -S '.error | del(.details.file)' "$work_dir/dist-fb.err" >"$work_dir/dist-fb.norm"
jq -S '.error | del(.details.file)' "$work_dir/dist-missing.err" >"$work_dir/dist-missing.norm"
cmp -s "$work_dir/dist-fb.norm" "$work_dir/dist-missing.norm" ||
  fail "两种读不到的情况除文件名外还有别的差异"
pass "两种读不到的情况错误完全一致（只回显请求的文件名）"

step "personal feedback：临时 HOME，无 Session、无 Whistle（feedback.md §1–§4）"
export HOME="$work_dir/fbhome"
mkdir -p "$HOME"
fb_dir="$HOME/.w2x/go-v1/personal/feedback"
cat >"$work_dir/fb-1.json" <<'JSON'
{
  "type": "problem",
  "summary": "合成例子：过滤式错误信息不够明确",
  "expected": "错误里说明哪个构造不被支持",
  "actual": "未定位",
  "reproduction": "合成例子：resB:/(?=a)/",
  "errorCode": "FILTER_REGEX_UNSUPPORTED",
  "sessionId": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  "command": "w2x traffic search 'resB:/(?=a)/'",
  "impact": "无法判断该改写过滤式还是等新版本"
}
JSON
"$pers" feedback --file - <"$work_dir/fb-1.json" >"$work_dir/fb-1.out" ||
  fail "personal 的 feedback（stdin）提交失败：$(cat "$work_dir/fb-1.out")"
[[ "$(jq -r '.command.id' "$work_dir/fb-1.out")" == "feedback.submit" ]] || fail "feedback 的 descriptor 不对"
[[ "$(jq -r '.command.dataVersion' "$work_dir/fb-1.out")" == "1" ]] || fail "feedback 的 dataVersion 不是 1"
[[ "$(jq -r '.data.stored' "$work_dir/fb-1.out")" == "true" ]] || fail "feedback 回执 stored 不是 true"
fb1_id="$(jq -r '.data.feedbackId' "$work_dir/fb-1.out")"
fb1_path="$(jq -r '.data.path' "$work_dir/fb-1.out")"
[[ "$fb1_path" == "$fb_dir/$fb1_id.json" ]] || fail "回执 path 不是 personal feedback 目录里的 <feedbackId>.json：$fb1_path"
[[ -f "$fb1_path" ]] || fail "回执给了路径但文件不存在：$fb1_path"
# 记录字段：Agent 的输入原样保存，CLI 补齐的字段按 feedback.md §4 的规则。
jq -e -s --arg id "$fb1_id" --arg v "$personal_version" '
  (.[0] as $in | .[1] as $rec |
    $rec.schemaVersion == 1
    and $rec.feedbackId == $id
    and $rec.flavor == "personal"
    and $rec.version == $v
    and $rec.type == $in.type
    and $rec.summary == $in.summary
    and $rec.expected == $in.expected
    and $rec.actual == $in.actual
    and $rec.reproduction == $in.reproduction
    and $rec.errorCode == $in.errorCode
    and $rec.sessionId == $in.sessionId
    and $rec.command == $in.command
    and $rec.impact == $in.impact)' "$work_dir/fb-1.json" "$fb1_path" >/dev/null ||
  fail "feedback 记录字段不对：$(jq -c . "$fb1_path")"
jq -e '.feedbackId | test("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")' "$fb1_path" >/dev/null ||
  fail "feedbackId 不是小写 UUID v4：$fb1_id"
jq -e '.createdAt | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[.][0-9]{3}Z$")' "$fb1_path" >/dev/null ||
  fail "createdAt 不是 UTC 毫秒 Z 结尾：$(jq -r '.createdAt' "$fb1_path")"
pass "无 Session、无 Whistle 也能提交（stdin），带 command/impact 的字段原样落盘"

step "personal feedback：--file <路径> 与省略可选字段"
printf '{"type":"workflow","summary":"合成例子：按文件路径提交","expected":"成功","actual":"成功"}\n' \
  >"$work_dir/fb-2.json"
"$pers" feedback --file "$work_dir/fb-2.json" >"$work_dir/fb-2.out" || fail "feedback（--file 路径）提交失败"
fb2_path="$(jq -r '.data.path' "$work_dir/fb-2.out")"
[[ -f "$fb2_path" ]] || fail "--file 提交后回执路径不存在：$fb2_path"
jq -e 'has("command") | not' "$fb2_path" >/dev/null || fail "没写 command 时记录里不该有 command 字段"
jq -e 'has("impact") | not' "$fb2_path" >/dev/null || fail "没写 impact 时记录里不该有 impact 字段"
pass "--file <路径> 可以提交，省略的可选字段不会写成空串"

step "personal feedback 负向：都是 usage/exit 2，且一条都没落盘（feedback.md §2、§5）"
feedback_negative() {
  local name="$1" want_reason="$2" want_field="$3" input="$4" before after code=0
  before="$(feedback_file_count "$fb_dir")"
  "$pers" feedback --file "$input" >"$work_dir/fb-neg-$name.out" 2>"$work_dir/fb-neg-$name.err" || code=$?
  [[ $code -eq 2 ]] || fail "feedback 负向（${name}）应 exit 2，实际 ${code}：$(cat "$work_dir/fb-neg-$name.err")"
  [[ ! -s "$work_dir/fb-neg-$name.out" ]] || fail "feedback 负向（${name}）不应写 stdout"
  [[ "$(jq -r '.error.category' "$work_dir/fb-neg-$name.err")" == "usage" ]] ||
    fail "feedback 负向（${name}）应是 usage：$(cat "$work_dir/fb-neg-$name.err")"
  [[ "$(jq -r '.error.code' "$work_dir/fb-neg-$name.err")" == "FEEDBACK_INPUT_INVALID" ]] ||
    fail "feedback 负向（${name}）错误码不是 FEEDBACK_INPUT_INVALID：$(cat "$work_dir/fb-neg-$name.err")"
  [[ "$(jq -r '.error.details.reason' "$work_dir/fb-neg-$name.err")" == "$want_reason" ]] ||
    fail "feedback 负向（${name}）reason 不是 ${want_reason}：$(cat "$work_dir/fb-neg-$name.err")"
  if [[ -n "$want_field" ]]; then
    [[ "$(jq -r '.error.details.field' "$work_dir/fb-neg-$name.err")" == "$want_field" ]] ||
      fail "feedback 负向（${name}）field 不是 ${want_field}：$(cat "$work_dir/fb-neg-$name.err")"
  fi
  after="$(feedback_file_count "$fb_dir")"
  [[ "$after" == "$before" ]] || fail "feedback 负向（${name}）落盘了：${before} → ${after}"
  pass "负向 ${name}：FEEDBACK_INPUT_INVALID / exit 2，没有新文件"
}

printf '{' >"$work_dir/fb-bad-json.json"
feedback_negative bad-json malformed-json "" "$work_dir/fb-bad-json.json"
printf '{"type":"problem","type":"problem","summary":"a","expected":"b","actual":"c"}' >"$work_dir/fb-dup.json"
feedback_negative duplicate-key duplicate type "$work_dir/fb-dup.json"
printf '{"type":"problem","summary":"a","expected":"b","actual":"c","bogus":1}' >"$work_dir/fb-unknown.json"
feedback_negative unknown-field unknown bogus "$work_dir/fb-unknown.json"
printf '{"type":"problem","expected":"b","actual":"c"}' >"$work_dir/fb-missing.json"
feedback_negative missing-summary missing summary "$work_dir/fb-missing.json"
printf '{"type":"other","summary":"a","expected":"b","actual":"c"}' >"$work_dir/fb-bad-type.json"
feedback_negative bad-type unsupported type "$work_dir/fb-bad-type.json"
{
  printf '{"type":"problem","summary":"a","expected":"b","actual":"c","reproduction":"'
  head -c 16500 /dev/zero | tr '\0' 'x'
  printf '"}'
} >"$work_dir/fb-too-large.json"
feedback_negative too-large too-large "" "$work_dir/fb-too-large.json"

step "personal feedback 并发：5 个进程同时提交得到 5 个不同 ID 与 5 个文件（feedback.md §4.1）"
conc_before="$(feedback_file_count "$fb_dir")"
conc_pids=""
for i in 1 2 3 4 5; do
  printf '{"type":"problem","summary":"cp5 并发合成例子 %s","expected":"并发提交全部成功","actual":"未定位"}\n' \
    "$i" >"$work_dir/fb-conc-$i.json"
  (
    "$pers" feedback --file "$work_dir/fb-conc-$i.json" \
      >"$work_dir/fb-conc-$i.out" 2>"$work_dir/fb-conc-$i.err"
  ) &
  conc_pids="$conc_pids $!"
done
for pid in $conc_pids; do
  wait "$pid" || fail "并发提交有进程失败（见 $work_dir/fb-conc-*.err）"
done
conc_ids=""
for i in 1 2 3 4 5; do
  [[ "$(jq -r '.data.stored' "$work_dir/fb-conc-$i.out")" == "true" ]] ||
    fail "并发提交 $i 没有成功回执：$(cat "$work_dir/fb-conc-$i.out" "$work_dir/fb-conc-$i.err")"
  conc_ids="$conc_ids$(jq -r '.data.feedbackId' "$work_dir/fb-conc-$i.out")
"
done
[[ "$(printf '%s' "$conc_ids" | sort -u | wc -l | tr -d ' ')" == "5" ]] ||
  fail "5 个并发提交的 feedbackId 不是 5 个不同值：$conc_ids"
conc_after="$(feedback_file_count "$fb_dir")"
[[ $((conc_before + 5)) -eq $conc_after ]] ||
  fail "并发提交后文件数应为 $((conc_before + 5))，实际 ${conc_after}"
pass "5 个进程同时提交：5 个不同 feedbackId、文件数 +5"

step "personal 数据目录权限：目录 0700、文件 0600（feedback.md §4）"
[[ "$(file_mode "$fb_dir")" == "700" ]] || fail "feedback 目录权限是 $(file_mode "$fb_dir")，预期 700"
find "$fb_dir" -type f >"$work_dir/fb-files.txt"
while IFS= read -r fb_file; do
  [[ "$(file_mode "$fb_file")" == "600" ]] || fail "$fb_file 权限是 $(file_mode "$fb_file")，预期 600"
done <"$work_dir/fb-files.txt"
pass "$(wc -l <"$work_dir/fb-files.txt" | tr -d ' ') 个反馈文件都是 0600，目录是 0700"

step "personal 正则专项统计：临时 HOME，不需要 Whistle（personal-regex-stats.md §1–§4）"
rx_home="$work_dir/rxhome"
dist_rx_home="$work_dir/distrxhome"
mkdir -p "$rx_home" "$dist_rx_home"
rx_stats="$rx_home/.w2x/go-v1/personal/regex/stats.ndjson"
# 只在语法上成立的 UUID v4：没有这个 Session，命令在解析目标时失败，但正则编译已经发生。
ghost_session="aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

run_search "$rx_home" "$pers" 'resB:/CP5REGEXBODYONLY4Z/i' "$work_dir/rx-1"
[[ $run_exit -eq 1 ]] || fail "带正则的 search 在没有 Session 时应 exit 1，实际 ${run_exit}：$(cat "$work_dir/rx-1.err")"
per_err1="$(jq -r '.error.code' "$work_dir/rx-1.err")"
[[ "$per_err1" == "SESSION_NOT_FOUND" ]] || fail "带正则的 search 应报 SESSION_NOT_FOUND：$(cat "$work_dir/rx-1.err")"

run_search "$rx_home" "$pers" 'resB:/(?=CP5LOOKAHEADSECRET5V)/' "$work_dir/rx-2"
[[ $run_exit -eq 2 ]] || fail "不支持的正则应 exit 2，实际 ${run_exit}：$(cat "$work_dir/rx-2.err")"
per_err2="$(jq -r '.error.code' "$work_dir/rx-2.err")"
[[ "$per_err2" == "FILTER_REGEX_UNSUPPORTED" ]] || fail "不支持的正则应报 FILTER_REGEX_UNSUPPORTED：$(cat "$work_dir/rx-2.err")"
[[ "$(jq -r '.error.details.construct' "$work_dir/rx-2.err")" == "lookahead" ]] ||
  fail "不支持的构造类别应为 lookahead：$(cat "$work_dir/rx-2.err")"

run_search "$rx_home" "$pers" 'CP5PLAINFILTERONLY7Q' "$work_dir/rx-3"
[[ $run_exit -eq 1 ]] || fail "不带正则的过滤式在没有 Session 时应 exit 1，实际 ${run_exit}"
per_err3="$(jq -r '.error.code' "$work_dir/rx-3.err")"
[[ "$per_err3" == "SESSION_NOT_FOUND" ]] || fail "不带正则的过滤式应报 SESSION_NOT_FOUND：$(cat "$work_dir/rx-3.err")"

[[ -f "$rx_stats" ]] || fail "personal 没有写正则统计文件：$rx_stats"
# 每条带过滤式的 search 一行；meta 行声明本文件的记录起点（§3.1）。
jq -e -s --arg v "$personal_version" '
  ([.[] | select(.recordType == "meta")] | length) >= 1
  and ([.[] | select(.recordType == "meta")] | all(.flavor == "personal" and .version == $v))
  and ([.[] | select(.recordType != "meta" and .recordType != "command")] | length) == 0' "$rx_stats" >/dev/null ||
  fail "统计文件的 meta 记录不对：$(cat "$rx_stats")"
jq -e -s '([.[] | select(.recordType == "command")] | length) == 3' "$rx_stats" >/dev/null ||
  fail "三条带过滤式的命令应恰好写 3 行命令记录：$(cat "$rx_stats")"
# 命令记录按写入顺序排列：先带正则（编译成功），再不支持的正则，最后不带正则的过滤式。
jq -e -s --arg v "$personal_version" '
  [.[] | select(.recordType == "command")] as $c
  | ($c[0].descriptor == "traffic.search/2"
     and $c[0].regexCount == 1
     and $c[0].regexes[0].field == "res.body"
     and $c[0].regexes[0].flags == "i"
     and $c[0].regexes[0].outcome == "compiled"
     and $c[0].regexes[0].construct == ""
     and $c[0].terminal.status == "error"
     and $c[0].terminal.category == "operational"
     and $c[0].terminal.code == "SESSION_NOT_FOUND"
     and $c[0].version == $v and $c[0].flavor == "personal")' "$rx_stats" >/dev/null ||
  fail "带正则那条记录的字段不对：$(cat "$rx_stats")"
jq -e -s '
  [.[] | select(.recordType == "command")] as $c
  | ($c[1].regexCount == 1
     and $c[1].regexes[0].field == "res.body"
     and $c[1].regexes[0].flags == ""
     and $c[1].regexes[0].outcome == "unsupported"
     and $c[1].regexes[0].construct == "lookahead"
     and $c[1].terminal.status == "error"
     and $c[1].terminal.category == "usage"
     and $c[1].terminal.code == "FILTER_REGEX_UNSUPPORTED")' "$rx_stats" >/dev/null ||
  fail "不支持的正则那条记录字段不对：$(cat "$rx_stats")"
jq -e -s '
  [.[] | select(.recordType == "command")] as $c
  | ($c[2].regexCount == 0
     and $c[2].regexes == []
     and $c[2].terminal.status == "error"
     and $c[2].terminal.code == "SESSION_NOT_FOUND")' "$rx_stats" >/dev/null ||
  fail "不带正则那条记录的 regexes 应为空数组：$(cat "$rx_stats")"
# 没有过滤表达式的 search 不是统计单位（§1），行数不能变。
rx_lines_before="$(wc -l <"$rx_stats" | tr -d ' ')"
HOME="$rx_home" W2X_SESSION="$ghost_session" "$pers" traffic search >/dev/null 2>&1 || true
rx_lines_after="$(wc -l <"$rx_stats" | tr -d ' ')"
[[ "$rx_lines_before" == "$rx_lines_after" ]] ||
  fail "没有过滤表达式的 traffic search 不应写统计：${rx_lines_before} → ${rx_lines_after}"
# 绝不写入正则源码、过滤式原文（§4）。
for token in 'resB:' 'CP5REGEXBODYONLY4Z' 'CP5LOOKAHEADSECRET5V' 'CP5PLAINFILTERONLY7Q'; do
  if grep -qF -e "$token" "$rx_stats"; then fail "正则统计里出现了过滤式/正则源码内容：${token}"; fi
done
pass "三条命令各一行、字段正确；没有过滤式的命令不记；记录里没有过滤式原文与正则源码"

step "distribution 不产生正则统计（flavor.md §4、§6）"
run_search "$dist_rx_home" "$dist" 'resB:/CP5REGEXBODYONLY4Z/i' "$work_dir/drx-1"
[[ $run_exit -eq 1 && "$(jq -r '.error.code' "$work_dir/drx-1.err")" == "$per_err1" ]] ||
  fail "distribution 与 personal 在同一条带正则命令上的结果应一致：exit=${run_exit} $(cat "$work_dir/drx-1.err")"
run_search "$dist_rx_home" "$dist" 'resB:/(?=CP5LOOKAHEADSECRET5V)/' "$work_dir/drx-2"
[[ $run_exit -eq 2 && "$(jq -r '.error.code' "$work_dir/drx-2.err")" == "$per_err2" ]] ||
  fail "distribution 与 personal 在同一条不支持正则上的结果应一致：exit=${run_exit} $(cat "$work_dir/drx-2.err")"
run_search "$dist_rx_home" "$dist" 'CP5PLAINFILTERONLY7Q' "$work_dir/drx-3"
[[ $run_exit -eq 1 && "$(jq -r '.error.code' "$work_dir/drx-3.err")" == "$per_err3" ]] ||
  fail "distribution 与 personal 在同一条不带正则命令上的结果应一致：exit=${run_exit} $(cat "$work_dir/drx-3.err")"
[[ ! -e "$dist_rx_home/.w2x/go-v1/personal" ]] || fail "distribution 写入了 personal 目录"
pass "同样的命令在 distribution 下退出码与错误码一致，没有产生任何 personal 统计"

step "切到真实 Whistle 的验收 HOME（默认真实 HOME，W2X_CP5_HOME 可换临时 HOME）"
if [[ -n "${W2X_CP5_HOME:-}" ]]; then
  mkdir -p "$W2X_CP5_HOME"
  export HOME="$W2X_CP5_HOME"
  export WHISTLE_PATH="$W2X_CP5_HOME/whistle-data"
  echo "演练模式：HOME=$HOME WHISTLE_PATH=$WHISTLE_PATH"
else
  export HOME="$ambient_home"
fi
cd "$work_dir"

step "w2x setup（F 节需要真实 Whistle）"
setup_json="$("$w2x" setup)" || fail "setup 失败：$setup_json"
echo "$setup_json" | jq -c '.data | {changed, whistle: {version: .whistle.version, source: .whistle.source}}'
[[ "$(echo "$setup_json" | jq -r '.data.whistle.version')" == "2.10.9" ]] ||
  fail "setup 解析出的 Whistle 版本不是 2.10.9"
pass "Whistle 2.10.9 就绪"

step "session new $session_name"
# 旧检查点的空基线不受宿主后来配置的 default profile 影响；注入另由 profile.sh 验收。
new_json="$("$w2x" session new "$session_name" --no-global-plugins --no-default-profile)" || fail "session new 失败：$new_json"
session_id="$(echo "$new_json" | jq -r '.data.session.session.id')"
storage_name="$(echo "$new_json" | jq -r '.data.session.durable.storage')"
port="$(echo "$new_json" | jq -r '.data.session.durable.currentRun.port')"
[[ "$(echo "$new_json" | jq -r '.data.session.session.lifecycle')" == "running" ]] ||
  fail "new 之后 lifecycle 不是 running"
session_dir="$HOME/.w2x/go-v1/sessions/$session_id"
diag_file="$session_dir/diagnostics/events.ndjson"
# diagnostics.md §2：session.new 在 state 发布前没有目标，不写事件；目录由第一条可解析的命令创建。
[[ ! -e "$session_dir/diagnostics" ]] || fail "session new 就写了诊断日志"
echo "    id=${session_id} port=${port} dir=${session_dir}"
pass "Session 已创建并运行，此时还没有诊断目录"

step "几条命令后 diagnostics/events.ndjson 有对应行（diagnostics.md §3）"
"$w2x" session status "$session_id" >/dev/null || fail "session status 失败"
"$w2x" rules add cp5-diag "example.com statusCode://418" >/dev/null || fail "rules add 失败"
"$w2x" rules list >/dev/null || fail "rules list 失败"
# 同一个 Session 换 personal 产物再跑一条只读命令：两版都写诊断日志（ADR 0020 R36），flavor 各记各的。
"$pers" session status "$session_id" >/dev/null || fail "personal 的 session status 失败"
[[ -f "$diag_file" ]] || fail "没有 diagnostics/events.ndjson：$diag_file"
diag_count="$(wc -l <"$diag_file" | tr -d ' ')"
[[ "$diag_count" == "4" ]] || fail "应有 4 条诊断事件，实际 ${diag_count}：$(cat "$diag_file")"
diag_ids=(session.status rules.add rules.list session.status)
diag_flavors=(distribution distribution distribution personal)
diag_data_versions=(2 1 2 2)
for i in 0 1 2 3; do
  line="$(sed -n "$((i + 1))p" "$diag_file")"
  diag_eq "$line" '.schemaVersion' 2
  diag_eq "$line" 'keys_unsorted | join(",")' 'schemaVersion,timestamp,w2xVersion,flavor,command,outcome,durationMs,lifecycle,sourceEpoch,self'
  diag_eq "$line" '.self | keys_unsorted | join(",")' 'cpuMs,maxRssBytes'
  diag_eq "$line" '.timestamp | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[.][0-9]{3}Z$")' true
  diag_eq "$line" '.w2xVersion' "$dist_version"
  diag_eq "$line" '.flavor' "${diag_flavors[$i]}"
  diag_eq "$line" '.command.id' "${diag_ids[$i]}"
  diag_eq "$line" '.command.dataVersion' "${diag_data_versions[$i]}"
  diag_eq "$line" '.outcome.status' success
  diag_eq "$line" '.outcome | keys_unsorted | join(",")' status
  diag_eq "$line" '(.durationMs >= 0)' true
  diag_eq "$line" '.lifecycle' running
  diag_eq "$line" '.sourceEpoch | type' string
  diag_eq "$line" '.sourceEpoch | test("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")' true
done
pass "4 条事件（含 personal 的一条）字段、顺序、flavor、dataVersion 都与 diagnostics.md §3 一致"

step "session stop 之后诊断日志仍在（diagnostics.md §5）"
"$w2x" session stop "$session_id" >/dev/null || fail "session stop 失败"
[[ -f "$diag_file" ]] || fail "session stop 之后诊断文件不见了"
diag_count="$(wc -l <"$diag_file" | tr -d ' ')"
[[ "$diag_count" == "5" ]] || fail "stop 之后应有 5 条诊断事件，实际 ${diag_count}：$(cat "$diag_file")"
stop_line="$(sed -n '5p' "$diag_file")"
diag_eq "$stop_line" '.command.id' session.stop
diag_eq "$stop_line" '.outcome.status' success
diag_eq "$stop_line" '.lifecycle' stopped
pass "stop 保留 events.ndjson，并追加一条 lifecycle=stopped 的 session.stop"

step "同一 Session 上 3 个并发 rules add 全部成功（ADR 0020 R44）"
lock_pids=""
for i in 1 2 3; do
  (
    "$w2x" rules add "cp5-lock-$i" "example.com statusCode://41$i" \
      >"$work_dir/lock-$i.out" 2>"$work_dir/lock-$i.err"
  ) &
  lock_pids="$lock_pids $!"
done
for pid in $lock_pids; do
  wait "$pid" || fail "并发 rules add 有进程失败（见 $work_dir/lock-*.err）"
done
for i in 1 2 3; do
  [[ "$(jq -r '.ok' "$work_dir/lock-$i.out" 2>/dev/null)" == "true" ]] ||
    fail "并发 rules add $i 没有成功：$(cat "$work_dir/lock-$i.out" "$work_dir/lock-$i.err")"
  [[ ! -s "$work_dir/lock-$i.err" ]] || fail "并发 rules add $i 写了 stderr：$(cat "$work_dir/lock-$i.err")"
done
"$w2x" rules list >"$work_dir/rules.json" || fail "rules list 失败"
for i in 1 2 3; do
  jq -e --arg name "cp5-lock-$i" '[.data[].name] | index($name) != null' "$work_dir/rules.json" >/dev/null ||
    fail "rules list 里没有 cp5-lock-${i}：$(jq -c '[.data[].name]' "$work_dir/rules.json")"
done
pass "3 个同时起步的 rules add 都成功（排队而非一起报 SESSION_LOCKED），三条规则都在"

step "session kill：整个 Session 目录（含诊断日志）删除"
kill_json="$("$w2x" session kill "$session_id")" || fail "session kill 失败：$kill_json"
echo "$kill_json" | jq -c '.data | {changed, resources}'
[[ ! -e "$session_dir" ]] || fail "kill 之后 Session 目录仍在：$session_dir"
killed_session="$session_id"
session_id=""
pass "kill 之后 sessions/${killed_session} 整个目录不在"

step "前后对比：全局 w2 状态与残留进程"
[[ "$(HOME="$ambient_home" global_w2_snapshot)" == "$before_w2" ]] || fail "全局 w2 的路径或版本变了"
pass "全局 w2 没动"
# kill 返回时不应再有本次 Session 的进程；给 10 秒余量等进程表刷新。
# 只按本次 storage 名（含本次 UUID）查，不按模式杀；storage 名为空时跳过，避免变成「匹配所有进程」。
[[ -n "$storage_name" ]] || fail "session new 的回执里没有 storage 名，无法做残留检查"
for _ in $(seq 1 10); do
  pgrep -f -- "$storage_name" >/dev/null || break
  sleep 1
done
if pgrep -f -- "$storage_name" >/dev/null; then
  fail "仍有本次 Session 的进程：$(pgrep -f -- "$storage_name" | tr '\n' ' ')"
fi
pass "本次 Session 没有残留进程"

printf '\n检查点 5 验收全部通过。\n'