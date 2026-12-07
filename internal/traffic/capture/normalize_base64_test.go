package capture

import (
	"encoding/base64"
	"math/rand"
	"regexp"
	"testing"
)

// legacyCanonicalBase64Pattern 是被替换掉的正则，只留在测试里作为等价性基准。
var legacyCanonicalBase64Pattern = regexp.MustCompile(`^([A-Za-z0-9+/]{4})*([A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`)

// legacyIsCanonicalBase64 是逐字节实现之前的完整判定（正则形状 + 尾部补位可原样编码回去）。
//
// 保留它只为断言“新旧实现结果一致”：正则本身在生产代码里每字节都要付出回溯代价，
// 但作为小输入的语义基准仍然可靠。
func legacyIsCanonicalBase64(value string) bool {
	if !legacyCanonicalBase64Pattern.MatchString(value) {
		return false
	}
	if len(value) < 1 || value[len(value)-1] != '=' {
		return true
	}
	finalQuantum := value[len(value)-4:]
	decoded, err := base64.StdEncoding.DecodeString(finalQuantum)
	if err != nil {
		return false
	}
	return base64.StdEncoding.EncodeToString(decoded) == finalQuantum
}

// TestCanonicalBase64Shape 覆盖形状判定的各类边界。
//
// shape 与 canon 分开断言：`QR==` 这类补位组形状合法但不可原样编码回去，必须只被后半段拒绝，
// 否则“非规范补位”会被误报成形状错误。
func TestCanonicalBase64Shape(t *testing.T) {
	cases := []struct {
		name  string
		value string
		shape bool
		canon bool
	}{
		{name: "empty", value: "", shape: true, canon: true},
		{name: "no padding", value: "TWFu", shape: true, canon: true},
		{name: "one padding", value: "TWE=", shape: true, canon: true},
		{name: "two padding", value: "TQ==", shape: true, canon: true},
		{name: "padded then full quantum", value: "TWFuTQ==", shape: true, canon: true},
		{name: "triple padding", value: "TQ===", shape: false, canon: false},
		{name: "quadruple padding", value: "====", shape: false, canon: false},
		{name: "single char then triple padding", value: "A===", shape: false, canon: false},
		{name: "lone padding", value: "=", shape: false, canon: false},
		{name: "padding in middle", value: "TW=E", shape: false, canon: false},
		{name: "padding before alphabet", value: "AA=A", shape: false, canon: false},
		{name: "length not multiple of four", value: "TWE", shape: false, canon: false},
		{name: "two chars", value: "TW", shape: false, canon: false},
		{name: "url safe dash", value: "TWFu-", shape: false, canon: false},
		{name: "url safe underscore", value: "TWF_", shape: false, canon: false},
		{name: "space", value: "TW Fu", shape: false, canon: false},
		{name: "trailing newline", value: "TWFu\n", shape: false, canon: false},
		{name: "non ascii", value: "中文==", shape: false, canon: false},
		{name: "non canonical two padding", value: "QR==", shape: true, canon: false},
		{name: "non canonical two padding zero", value: "AB==", shape: true, canon: false},
		{name: "canonical zero bytes", value: "AAA=", shape: true, canon: true},
		{name: "alphabet edges", value: "AZaz09+/", shape: true, canon: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := canonicalBase64Shape(testCase.value); got != testCase.shape {
				t.Fatalf("canonicalBase64Shape(%q) = %v, want %v", testCase.value, got, testCase.shape)
			}
			if got := isCanonicalBase64(testCase.value); got != testCase.canon {
				t.Fatalf("isCanonicalBase64(%q) = %v, want %v", testCase.value, got, testCase.canon)
			}
		})
	}
}

// TestCanonicalBase64MatchesLegacyRegex 用随机生成与变异的输入断言新实现与旧正则等价。
//
// 变异覆盖“插入/删除/替换成 `=` 或其他非法字节”，因为逐字节实现最容易在补位位置和长度
// 取模上写出与正则不同的判定；固定种子保证失败可复现。
func TestCanonicalBase64MatchesLegacyRegex(t *testing.T) {
	random := rand.New(rand.NewSource(20260104))
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	const noise = "=_- \n\t\x00\xff<>"

	inputs := []string{"", "=", "==", "TQ==", "QR==", "TWFu", "TWE=", "TQ==="}
	for i := 0; i < 2000; i++ {
		length := random.Intn(13)
		buffer := make([]byte, length)
		for j := range buffer {
			buffer[j] = alphabet[random.Intn(len(alphabet))]
		}
		input := string(buffer)
		switch i % 4 {
		case 0:
			// 原样保留：覆盖“长度恰好合法”的字母表串。
		case 1:
			// 换成一个真实编码：覆盖合法补位形态的所有余数（0/1/2 字节）。
			raw := make([]byte, random.Intn(10))
			for j := range raw {
				raw[j] = byte(random.Intn(256))
			}
			input = base64.StdEncoding.EncodeToString(raw)
		case 2:
			// 随机插入/替换一个噪声字节，覆盖非法字符与中间补位。
			noiseByte := noise[random.Intn(len(noise))]
			position := 0
			if len(input) > 0 {
				position = random.Intn(len(input))
				input = input[:position] + string(noiseByte) + input[position:]
			} else {
				input = string(noiseByte)
			}
		default:
			// 追加 1–2 个补位，制造“长度不对但尾部像补位”的边界。
			input += string(byte('='))
			if random.Intn(2) == 0 {
				input += "="
			}
		}
		inputs = append(inputs, input)
	}
	for _, input := range inputs {
		want := legacyIsCanonicalBase64(input)
		if got := isCanonicalBase64(input); got != want {
			t.Fatalf("isCanonicalBase64(%q) = %v, legacy = %v", input, got, want)
		}
	}
}
