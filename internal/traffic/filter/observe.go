package filter

import (
	"net"
	"strings"
)

// 本文件提供观察状态机（`traffic wait`，检查点 4）需要的两个只读查询：
// 「过滤式是否显式要求 HTTPS 隧道」与「过滤式里的 host 条件」。
//
// 两者都只读 AST，不做匹配、不改变求值结果。它们是 ADR 0019 R28 的前提：CONNECT 记录默认不能
// 作为 wait 的匹配结果（解密成功时 Whistle 根本不写 CONNECT 记录），但用户显式写了 `m:CONNECT`
// 或 `tunnel://` 时说明它要的就是隧道记录。

// connectMethod 是 HTTPS 隧道的请求方法（小写折叠后比较）。
const connectMethod = "connect"

// tunnelSchemeNeedle 是 Whistle 侧给隧道记录 URL 加的前缀。
//
// 依据 contracts/whistle-2.10.9-get-data.md §8：Whistle 的 `checkItem` 对 `isHttps` 记录先拼
// `tunnel://` 再做子串匹配，因此过滤式里写 `tunnel://` 是用户表达“我要隧道记录”的另一种方式。
const tunnelSchemeNeedle = "tunnel://"

// RequiresTunnel 报告过滤式是否显式要求 HTTPS 隧道记录。
//
// 判定只在能证明的语法事实上进行（保守）：
//   - method 字段的完全相等列表包含 `connect`（如 `m:get,CONNECT`）；
//   - url/domain 字段的子串条件包含 `tunnel://`：这是 Whistle 隧道记录的 URL 前缀。
//
// 任一分支出现上述条件就算“显式要求”：析取中的另一条分支仍可能命中已解密请求，此时把 CONNECT
// 记录当候选交给求值判定是安全的（多读一条），而反过来跳过它就可能漏掉用户明确想要的记录。
//
// 正则条件不算：`m:/^CONNECT$/` 能否排除内层 HTTPS 记录无法在语法层证明，所以一律按“没有显式
// 要求隧道”处理，由 CONNECT 诊断 warning 提示用户改用 `m:CONNECT`。
func (f *Filter) RequiresTunnel() bool {
	if f == nil {
		return false
	}
	scan := &observeScan{seen: map[string]bool{}}
	scan.walk(f.root)
	return scan.requiresTunnel
}

// HostConditions 返回过滤式里可以当作 host 条件的子串（小写，按 AST 中序遍历去重）。
//
// 条件来自两处：
//   - `d:` 子串谓词：DSL 的 domain 字段就是 URL hostname，因此子串本身就是 host 条件，**不要求
//     含点**（`d:localhost`、`d:intranet-host` 都指向一台具体主机）；
//   - `url` 子串谓词里能取出 host 的那一段：去掉 `scheme://`、路径/查询、端口后仍含 `.` 的片段
//     （例如 `https://api.example.com/v1` → `api.example.com`）。
//
// url 条件比 domain 更保守：没有点的片段与路径片段在语法上无法区分（`/api/login`、`localhost`），
// 把它当 host 会给出误导性的“HTTPS 未解密”警告。取不到就返回空切片：空切片表示“无法判断”，
// 调用方据此不产生 warning。
func (f *Filter) HostConditions() []string {
	if f == nil {
		return nil
	}
	scan := &observeScan{seen: map[string]bool{}}
	scan.walk(f.root)
	if len(scan.hosts) == 0 {
		return nil
	}
	return append([]string(nil), scan.hosts...)
}

// observeScan 是一次 AST 遍历收集到的观察侧事实。
type observeScan struct {
	requiresTunnel bool
	hosts          []string
	seen           map[string]bool
}

// walk 按中序遍历 AST，收集隧道要求与 host 条件。
func (s *observeScan) walk(n *Node) {
	if n == nil {
		return
	}
	if n.Kind != NodePredicate {
		s.walk(n.Left)
		s.walk(n.Right)
		return
	}
	predicate := n.Predicate
	if predicate == nil {
		return
	}
	if predicate.Field == FieldMethod && predicate.Pattern.Kind == PatternExact {
		if matchExact(FieldMethod, predicate.Pattern.Values, connectMethod) {
			s.requiresTunnel = true
		}
		return
	}
	if predicate.Pattern.Kind != PatternSubstring {
		return
	}
	needle := strings.ToLower(predicate.Pattern.Substring)
	switch predicate.Field {
	case FieldDomain:
		if strings.Contains(needle, tunnelSchemeNeedle) {
			s.requiresTunnel = true
		}
		if host := domainNeedle(needle); host != "" {
			s.addHost(host)
		}
	case FieldURL:
		if strings.Contains(needle, tunnelSchemeNeedle) {
			s.requiresTunnel = true
		}
		if host := hostNeedle(needle); host != "" {
			s.addHost(host)
		}
	}
}

// addHost 记录一个 host 子串，保持首次出现的顺序并去重。
func (s *observeScan) addHost(host string) {
	if s.seen[host] {
		return
	}
	s.seen[host] = true
	s.hosts = append(s.hosts, host)
}

// hostNeedle 从一条 `url` 子串条件里取出可以当 host 条件使用的片段。
//
// 这里的目的不是下推，而是判断一条 CONNECT 记录的 host 是否落在用户关心的范围内，因此只接受
// 能明确看出是主机的片段：去掉 scheme、路径、查询、端口与 IPv6 方括号后仍含 `.` 的部分。
// url 条件里没有点的片段（`localhost`、`/api/login` 截出的 `api`）与路径片段无法区分，返回空串。
func hostNeedle(needle string) string {
	value := hostFragment(needle)
	if !strings.Contains(value, ".") {
		return ""
	}
	return value
}

// domainNeedle 从一条 `d:` 子串条件里取出 host 片段。
//
// DSL 的 domain 字段本身就是 URL hostname，子串不需要含点：`d:localhost`、`d:intranet-host` 是
// 用户明确指定的一台主机，CONNECT 记录命中时必须能发 TRAFFIC_HTTPS_NOT_DECRYPTED（否则本机/局域网
// 上的 HTTPS 解密失败只剩 tunnelsSkipped 计数，warnings 为空）。scheme、路径、端口与 IPv6 方括号
// 仍要去掉，因为 `d:` 的子串也可以写成 URL 片段（`d:tunnel://api.example.com`）。
func domainNeedle(needle string) string {
	return hostFragment(needle)
}

// hostFragment 去掉 scheme、路径/查询、端口与 IPv6 方括号，返回子串里的 host 片段。
//
// 取不到（空片段，例如只写了 `tunnel://`）时返回空串，调用方不得把它当 host 条件记录。
func hostFragment(needle string) string {
	value := strings.TrimSpace(needle)
	if index := strings.Index(value, "://"); index >= 0 {
		value = value[index+len("://"):]
	}
	if cut := strings.IndexAny(value, "/?#"); cut >= 0 {
		value = value[:cut]
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	return strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
}
