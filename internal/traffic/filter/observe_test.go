package filter

import (
	"reflect"
	"testing"
)

// compileForObserve 编译一个表达式，供只读查询测试使用。
func compileForObserve(t *testing.T, source string) *Filter {
	t.Helper()
	compiled, err := Compile(source, Options{})
	if err != nil {
		t.Fatalf("Compile(%q) error = %v", source, err)
	}
	return compiled
}

// TestRequiresTunnel 覆盖 R28 的“显式要求隧道”判定。
//
// 判定只看非正则语法：method 列表中的 CONNECT 与含 `tunnel://` 的 url/domain 条件算显式要求，正则与其它字段
// 不算（无法在语法层证明它排除了已解密的内层记录）。
func TestRequiresTunnel(t *testing.T) {
	cases := []struct {
		name     string
		source   string
		required bool
	}{
		{name: "method connect", source: "m:CONNECT", required: true},
		{name: "method connect list", source: "m:get,CONNECT", required: true},
		{name: "quoted method connect list", source: `m:"get,connect"`, required: true},
		{name: "method list without connect", source: "m:get,CONN", required: false},
		{name: "method containing connect", source: "m:XCONNECT", required: false},
		{name: "method connect lowercase", source: "m:connect && d:example.com", required: true},
		{name: "method connect in disjunction", source: "m:CONNECT || s:200", required: true},
		{name: "tunnel scheme in url", source: "tunnel://example.com", required: true},
		{name: "tunnel scheme with host", source: "tunnel://api.example.com/x", required: true},
		{name: "tunnel scheme in domain", source: "d:tunnel://api.example.com", required: true},
		{name: "plain url", source: "api.example.com", required: false},
		{name: "method regex", source: "m:/^connect$/i", required: false},
		{name: "partial method", source: "m:CONN", required: false},
		{name: "status only", source: "s:200", required: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			compiled := compileForObserve(t, testCase.source)
			if got := compiled.RequiresTunnel(); got != testCase.required {
				t.Fatalf("RequiresTunnel(%q) = %v, want %v", testCase.source, got, testCase.required)
			}
		})
	}
	if (&Filter{}).RequiresTunnel() {
		t.Fatal("nil AST must not require tunnel")
	}
}

// TestHostConditions 覆盖 host 条件提取：`d:` 子串与能从 url 条件里认出的 host。
func TestHostConditions(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   []string
	}{
		{name: "domain condition", source: "d:example.com", want: []string{"example.com"}},
		// `d:` 的子串本身就是主机名，没有点也是合法 host（局域网/本机名）。
		{name: "domain without dot", source: "d:localhost", want: []string{"localhost"}},
		// 裸 url 子串仍然保守：没有点的片段与路径片段无法区分，不当 host 条件。
		{name: "bare url needle without dot", source: "localhost", want: nil},
		{
			name:   "url condition keeps host",
			source: "https://api.example.com/v1",
			want:   []string{"api.example.com"},
		},
		{
			name:   "scheme and port",
			source: "https://api.example.com:8443/x",
			want:   []string{"api.example.com"},
		},
		{name: "path only", source: "/api/login", want: nil},
		{name: "short needle", source: "api", want: nil},
		{name: "regex url", source: "/example\\.com/", want: nil},
		{
			name:   "union of branches keeps order",
			source: "d:b.example && (d:a.example || https://c.example/x)",
			want:   []string{"b.example", "a.example", "c.example"},
		},
		{
			name:   "duplicate deduped",
			source: "d:example.com || https://example.com/x",
			want:   []string{"example.com"},
		},
		{name: "no host condition", source: "m:POST && s:200", want: nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			compiled := compileForObserve(t, testCase.source)
			got := compiled.HostConditions()
			if !reflect.DeepEqual(got, testCase.want) {
				t.Fatalf("HostConditions(%q) = %#v, want %#v", testCase.source, got, testCase.want)
			}
		})
	}
	if got := (&Filter{}).HostConditions(); got != nil {
		t.Fatalf("nil AST HostConditions = %#v, want nil", got)
	}
}

// TestHostNeedleIPv6 确认 IPv6 字面量不会被误当成 host 条件（没有点，无法与路径片段区分）。
func TestHostNeedleIPv6(t *testing.T) {
	if got := hostNeedle("[::1]:8443"); got != "" {
		t.Fatalf("hostNeedle(ipv6) = %q, want empty", got)
	}
	if got := hostNeedle("https://127.0.0.1:8443/x"); got != "127.0.0.1" {
		t.Fatalf("hostNeedle(ipv4) = %q, want 127.0.0.1", got)
	}
}

// TestDomainNeedleKeepsBareHost 确认 `d:` 条件的片段去掉 scheme/路径/端口/方括号后就是 host，
// 不要求含点：`d:localhost`、`d:intranet-host` 都是用户明确指定的一台主机。
func TestDomainNeedleKeepsBareHost(t *testing.T) {
	cases := map[string]string{
		"localhost":              "localhost",
		"intranet-host":          "intranet-host",
		"intranet-host:8080":     "intranet-host",
		"[::1]:8443":             "::1",
		"https://localhost/v1":   "localhost",
		"https://localhost?x=1":  "localhost",
		"tunnel://localhost:443": "localhost",
		"":                       "",
		"tunnel://":              "",
	}
	for needle, want := range cases {
		if got := domainNeedle(needle); got != want {
			t.Fatalf("domainNeedle(%q) = %q, want %q", needle, got, want)
		}
	}
}
