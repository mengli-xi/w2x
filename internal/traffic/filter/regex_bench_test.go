package filter

// 本文件是 WP0 的 Go 正则基准，只测量 regexp 在最坏输入上的耗时与编译后程序规模，
// 用来给 ADR 0018 R26 的两个上限（编译后指令数、单字段字节数）提供量级依据。
//
// 它不实现过滤逻辑、不定义过滤器类型、不依赖过滤 DSL：基准直接使用 regexp 包，
// 这样即使过滤器实现还没落地也能独立运行。测试机器与 Go 版本的结论写在
// docs/notes/benchmarks/regex-go.md，属于量级参考，不是 SLA。

import (
	"fmt"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"testing"
)

// regexBenchPattern 是一个被测量的正则及其在 ADR 0018 R26 里的代表性说明。
type regexBenchPattern struct {
	// name 是子基准名，写进基准报告。
	name string
	// expression 是 Go 正则源码。
	expression string
	// note 记录该模式代表哪一类用户输入。
	note string
}

// regexBenchPatterns 覆盖 WP0 要求的五类模式。
//
// 前三条代表常见、低风险的过滤条件；后两条是“看起来很短但编译后程序很大”的写法，
// 正是指令数上限要拦截的对象。
var regexBenchPatterns = []regexBenchPattern{
	{
		name:       "literal-prefix",
		expression: `^https?://api\.example\.com/v1/users`,
		note:       "有字面前缀的简单正则（常见 URL 过滤）",
	},
	{
		name:       "case-insensitive-substring",
		expression: `(?i)content-type:\s*application/json`,
		note:       "大小写折叠的子串匹配",
	},
	{
		name:       "char-class",
		expression: `[a-zA-Z0-9_.-]{3,32}@[a-z0-9-]{2,}\.(com|cn|net|org)`,
		note:       "字符类组合（邮箱/域名形态）",
	},
	{
		name:       "nested-repeat",
		expression: `(\w+\s*){1,20}qqqq`,
		note:       "嵌套重复：Go 仍是线性时间，但每字节活跃状态很多",
	},
	{
		name:       "large-program",
		expression: `([a-z0-9]{1,30}:){1,30}Z`,
		note:       "编译后指令数很大的写法（30×30 的重复嵌套）",
	},
}

// regexBenchSizes 是 WP0 要求的三种输入规模（1 / 3 / 16 MiB）。
var regexBenchSizes = []int{1 << 20, 3 << 20, 16 << 20}

// mustPrefix 返回编译结果的字面前缀（完整锚定前缀时第二个返回值为 true）。
//
// 它只用于日志：正则能不能靠字面前缀预筛，直接决定“看起来相同的耗时”是否可比。
func mustPrefix(prog *syntax.Prog) string {
	prefix, complete := prog.Prefix()
	if complete {
		return prefix + "(完整)"
	}
	return prefix
}

// regexBenchInput 是一份生成好的输入正文。
type regexBenchInput struct {
	// name 是输入形态名（ascii / utf8）。
	name string
	// data 是正文内容。
	data []byte
}

// regexBenchSeed 固定随机种子：同一台机器上两次运行的输入完全一致，基准结果可比；
// 不同机器之间仍然只比较量级。
const regexBenchSeed = 20261106

// regexBenchASCII 返回随机可打印 ASCII（含空格与常见标点）。
//
// 字母表刻意不含 q 与 Z：nested-repeat/large-program 两个模式以 qqqq / Z 结尾，
// 若随机正文偶发命中就会提前返回，测到的不是最坏扫描成本。去掉它们以后每次都是
// 完整非命中扫描，重复运行结果稳定，也才是预算要覆盖的上界。
func regexBenchASCII(size int, seed int64) []byte {
	random := rand.New(rand.NewSource(seed))
	alphabet := []byte("abcdefghijklmnoprstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXY0123456789 .,:;/-_=@?&%")
	data := make([]byte, size)
	for index := range data {
		data[index] = alphabet[random.Intn(len(alphabet))]
	}
	return data
}

// regexBenchUTF8 返回随机 UTF-8（ASCII 与 2–4 字节字符混合）。
func regexBenchUTF8(size int, seed int64) []byte {
	random := rand.New(rand.NewSource(seed))
	// 同样去掉 q：与 regexBenchASCII 保持“不会提前命中 qqqq”的前提。
	runes := []rune("abcdefghijklmnoprstuvwxyz0123456789 漢字測試中文資料日本語한국어éàüßñ€→★♥")
	data := make([]byte, 0, size)
	for len(data) < size {
		if random.Intn(4) == 0 {
			char := runes[random.Intn(len(runes))]
			data = append(data, string(char)...)
			continue
		}
		data = append(data, byte('a'+random.Intn(26)))
	}
	return data[:size]
}

// regexBenchInputs 返回两种输入形态。
func regexBenchInputs(size int) []regexBenchInput {
	return []regexBenchInput{
		{name: "ascii", data: regexBenchASCII(size, regexBenchSeed+int64(size))},
		{name: "utf8", data: regexBenchUTF8(size, regexBenchSeed+int64(size)+1)},
	}
}

// regexProgramSize 返回语法检查通过后的编译结果与指令数。
//
// 这里刻意先走 syntax.Parse（与生产侧“先用 Go 原生语法解析验证用户输入”的步骤一致），
// 再 Compile 成 Prog：指令数是 R26 上限的判定对象。
func regexProgramSize(expression string) (*syntax.Prog, error) {
	parsed, err := syntax.Parse(expression, syntax.Perl)
	if err != nil {
		return nil, err
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return nil, err
	}
	return prog, nil
}

// TestRegexProgramInstructionCounts 打印每个模式的编译后指令数。
//
// 不设断言：上限取值是人类决策（ADR 0018 R26），测试只负责把事实写进日志，
// 方便用 `go test ./internal/traffic/filter -run TestRegexProgramInstructionCounts -v` 复现。
func TestRegexProgramInstructionCounts(t *testing.T) {
	for _, pattern := range regexBenchPatterns {
		prog, err := regexProgramSize(pattern.expression)
		if err != nil {
			t.Fatalf("%s: 编译失败: %v", pattern.name, err)
		}
		if len(prog.Inst) == 0 {
			t.Fatalf("%s: 编译结果没有指令", pattern.name)
		}
		t.Logf("%s\t%s\t指令数=%d\t锚定前缀=%v\t说明=%s",
			pattern.name, pattern.expression, len(prog.Inst), mustPrefix(prog), pattern.note)
	}
}

// BenchmarkRegexMatch 测量五类正则在 1/3/16 MiB 输入上的单次匹配耗时。
//
// 每个子基准都报告字节数与编译后指令数，便于把“耗时”与“程序规模”放在同一张表里比较：
// 这正是 R26 需要的数据。子基准不做预先锚定（没有字面前缀预筛），测的是完整扫描成本。
func BenchmarkRegexMatch(b *testing.B) {
	for _, pattern := range regexBenchPatterns {
		compiled, err := regexp.Compile(pattern.expression)
		if err != nil {
			b.Fatalf("%s: %v", pattern.name, err)
		}
		prog, err := regexProgramSize(pattern.expression)
		if err != nil {
			b.Fatalf("%s: %v", pattern.name, err)
		}
		for _, size := range regexBenchSizes {
			for _, input := range regexBenchInputs(size) {
				name := fmt.Sprintf("%s/%dMiB/%s", pattern.name, size>>20, input.name)
				b.Run(name, func(b *testing.B) {
					b.SetBytes(int64(len(input.data)))
					b.ReportMetric(float64(len(prog.Inst)), "inst")
					b.ResetTimer()
					for index := 0; index < b.N; index++ {
						_ = compiled.Match(input.data)
					}
				})
			}
		}
	}
}

// BenchmarkRegexFindIndex 测量同样的正则在做位置查找（FindIndex）时的耗时。
//
// search/detail 的字段匹配需要位置与前缀截断，不只是布尔判定，因此单独测一条：
// 用它确认“布尔判定便宜、取位置略贵”的量级，不当成新的安全边界。
func BenchmarkRegexFindIndex(b *testing.B) {
	for _, pattern := range regexBenchPatterns {
		compiled, err := regexp.Compile(pattern.expression)
		if err != nil {
			b.Fatalf("%s: %v", pattern.name, err)
		}
		for _, size := range regexBenchSizes {
			for _, input := range regexBenchInputs(size) {
				name := fmt.Sprintf("%s/%dMiB/%s", pattern.name, size>>20, input.name)
				b.Run(name, func(b *testing.B) {
					b.SetBytes(int64(len(input.data)))
					b.ResetTimer()
					for index := 0; index < b.N; index++ {
						_ = compiled.FindIndex(input.data)
					}
				})
			}
		}
	}
}
