package process

import (
	"strconv"
	"strings"
	"testing"
)

const testBootID = "eae98c4a-4cbc-4f76-8b97-8a9fe41777d5"

func TestParseProcessStartIDGrammar(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		status TokenStatus
		scheme string
	}{
		{"linux token", "linux-proc-v1:" + testBootID + ":12345", TokenKnown, "linux-proc-v1"},
		{"darwin token", "darwin-ps-v1:" + testBootID + ":1783728000", TokenKnown, "darwin-ps-v1"},
		{"zero ticks", "linux-proc-v1:" + testBootID + ":0", TokenKnown, "linux-proc-v1"},
		// known scheme 的 UUID 只需是通用 UUID，不要求 v4。
		{"generic uuid", "linux-proc-v1:00000000-0000-0000-0000-000000000001:0", TokenKnown, "linux-proc-v1"},
		{"uppercase uuid", "linux-proc-v1:" + strings.ToUpper(testBootID) + ":1", TokenMalformed, "linux-proc-v1"},
		{"leading zero ticks", "linux-proc-v1:" + testBootID + ":0123", TokenMalformed, "linux-proc-v1"},
		{"trailing newline", "linux-proc-v1:" + testBootID + ":12345\n", TokenMalformed, ""},
		{"crlf", "darwin-ps-v1:" + testBootID + ":1\r\n", TokenMalformed, ""},
		{"missing ticks", "linux-proc-v1:" + testBootID, TokenMalformed, ""},
		{"extra field", "linux-proc-v1:" + testBootID + ":1:2", TokenMalformed, "linux-proc-v1"},
		{"negative ticks", "linux-proc-v1:" + testBootID + ":-1", TokenMalformed, "linux-proc-v1"},
		{"space payload", "linux-proc-v1:" + testBootID + ":1 2", TokenMalformed, ""},
		{"unknown scheme", "future-proc-v2:opaque.payload", TokenUnknownScheme, "future-proc-v2"},
		{"empty", "", TokenMalformed, ""},
		{"too long", "linux-proc-v1:" + testBootID + ":" + strings.Repeat("9", 300), TokenMalformed, ""},
		{"bad scheme chars", "Linux-proc-v1:" + testBootID + ":1", TokenMalformed, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parsed := ParseProcessStartID(test.value)
			if parsed.Status != test.status {
				t.Fatalf("status = %q, want %q", parsed.Status, test.status)
			}
			if test.status == TokenKnown && parsed.Token != test.value {
				t.Fatalf("token = %q, want %q", parsed.Token, test.value)
			}
			if test.scheme != "" && parsed.Scheme != test.scheme {
				t.Fatalf("scheme = %q, want %q", parsed.Scheme, test.scheme)
			}
		})
	}
}

func TestCompareProcessIdentity(t *testing.T) {
	identity := New(Options{Platform: "linux"})
	expected := "linux-proc-v1:" + testBootID + ":100"

	same := identity.Compare(expected, Live(expected, PrecisionTick))
	if same.Status != ComparisonSame {
		t.Fatalf("same = %+v", same)
	}
	reused := identity.Compare(expected, Live("linux-proc-v1:"+testBootID+":101", PrecisionTick))
	if reused.Status != ComparisonReused {
		t.Fatalf("reused = %+v", reused)
	}
	if missing := identity.Compare(expected, Missing()); missing.Status != ComparisonMissing {
		t.Fatalf("missing = %+v", missing)
	}
	unknown := identity.Compare(expected, Unknown(ReasonTimeout))
	if unknown.Status != ComparisonUnknown || unknown.Reason != ReasonTimeout {
		t.Fatalf("unknown = %+v", unknown)
	}
	crossScheme := identity.Compare(expected, Live("darwin-ps-v1:"+testBootID+":100", PrecisionSecond))
	if crossScheme.Status != ComparisonUnknown || crossScheme.Reason != ReasonCrossOrUnknownScheme {
		t.Fatalf("cross scheme = %+v", crossScheme)
	}
	future := identity.Compare(expected, Live("future-proc-v2:opaque", PrecisionTick))
	if future.Status != ComparisonUnknown || future.Reason != ReasonCrossOrUnknownScheme {
		t.Fatalf("future scheme = %+v", future)
	}
	malformedExpected := identity.Compare("linux-proc-v1:"+strings.ToUpper(testBootID)+":100", Live(expected, PrecisionTick))
	if malformedExpected.Status != ComparisonUnknown || malformedExpected.Reason != ReasonMalformedPlatformData {
		t.Fatalf("malformed expected = %+v", malformedExpected)
	}
	malformedGot := identity.Compare(expected, Live("linux-proc-v1:"+testBootID+":0100", PrecisionTick))
	if malformedGot.Status != ComparisonUnknown || malformedGot.Reason != ReasonMalformedPlatformData {
		t.Fatalf("malformed observation = %+v", malformedGot)
	}
}

// linuxStatLine 构造一条 /proc/<pid>/stat 内容：comm 之后的字段从 state（总第 3 字段）开始。
func linuxStatLine(pid int, comm string, threads, startTicks string) string {
	fields := []string{"S"}
	// ppid .. itrealvalue 共 18 个字段，最后补 starttime（总第 22 字段）。
	for index := 0; index < 18; index++ {
		if index == 17 {
			fields = append(fields, threads)
			continue
		}
		fields = append(fields, "0")
	}
	fields = append(fields, startTicks)
	return strconv.Itoa(pid) + " (" + comm + ") " + strings.Join(fields, " ")
}

func TestParseLinuxProcStatStartTicks(t *testing.T) {
	tests := []struct {
		name   string
		stat   string
		want   string
		wantOK bool
	}{
		{"plain", linuxStatLine(4242, "node", "4", "123456789"), "123456789", true},
		{"comm with spaces", linuxStatLine(4242, "my proxy worker", "4", "42"), "42", true},
		{"comm with parenthesis", linuxStatLine(4242, "w2 (proxy))", "4", "42"), "42", true},
		{"zero ticks", linuxStatLine(4242, "node", "4", "0"), "0", true},
		{"leading zeros canonicalised", linuxStatLine(4242, "node", "4", "007"), "7", true},
		{"missing fields", "4242 (node) S 1 2 3", "", false},
		{"no comm", "4242 node S 1 2 3", "", false},
		{"non digit ticks", linuxStatLine(4242, "node", "4", "12x"), "", false},
		{"non ascii", "4242 (nödé) " + strings.Repeat("0 ", 20), "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseLinuxProcStatStartTicks([]byte(test.stat))
			if ok != test.wantOK || got != test.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestParseDarwinLstartEpochSeconds(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
		wantOK bool
	}{
		{"two digit day", "Sat Jul 11 00:00:00 2026\n", "1783728000", true},
		{"single digit day padding", "Sat Jul  4 08:30:05 2026\n", "1783153805", true},
		{"trailing horizontal padding", "Sat Jul 11 00:00:00 2026 \t\n", "1783728000", true},
		{"native ps year padding", "Sun Jul 12 21:06:37 2026    \n", "1783890397", true},
		{"no trailing newline", "Sat Jul 11 00:00:00 2026", "1783728000", true},
		{"wrong weekday", "Sun Jul 11 00:00:00 2026\n", "", false},
		{"invalid calendar day", "Wed Feb 30 00:00:00 2026\n", "", false},
		{"crlf", "Sat Jul 11 00:00:00 2026\r\n", "", false},
		{"extra newline", "Sat Jul 11 00:00:00 2026\n\n", "", false},
		{"leading space", " Sat Jul 11 00:00:00 2026\n", "", false},
		{"leading zero day", "Sat Jul 011 00:00:00 2026\n", "", false},
		{"non ascii", "Sat Jul 11 00:00:00 2026 é\n", "", false},
		{"non latin month", "Sat 7月 11 00:00:00 2026\n", "", false},
		{"vertical tab padding", "Sat Jul 11 00:00:00 2026\u000b\n", "", false},
		{"injected suffix", "Sat Jul 11 00:00:00 2026 extra\n", "", false},
		{"injected second line", "Sat Jul 11 00:00:00 2026    \nextra\n", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseDarwinLstartEpochSeconds([]byte(test.output))
			if ok != test.wantOK || got != test.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestParseExactUUIDOutput(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{"lowercase with lf", testBootID + "\n", testBootID, true},
		{"uppercase normalised", strings.ToUpper(testBootID), testBootID, true},
		{"no newline", testBootID, testBootID, true},
		{"crlf", testBootID + "\r\n", "", false},
		{"two newlines", testBootID + "\n\n", "", false},
		{"trailing space", testBootID + " ", "", false},
		{"not a uuid", "not-a-uuid", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseExactUUIDOutput([]byte(test.input))
			if ok != test.wantOK || got != test.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestParseProcessStartIDLengthBoundary(t *testing.T) {
	// 长度上限是 256 字节：257 字节必须 malformed，正好 256 且语法合法的未知 scheme 是 unknown-scheme。
	payload := strings.Repeat("a", 256-len("future-proc-v2:")-1)
	atLimit := "future-proc-v2:" + payload + "x"
	if len(atLimit) != 256 {
		t.Fatalf("fixture length = %d", len(atLimit))
	}
	if parsed := ParseProcessStartID(atLimit); parsed.Status != TokenUnknownScheme {
		t.Fatalf("at-limit status = %q", parsed.Status)
	}
	if parsed := ParseProcessStartID(atLimit + "x"); parsed.Status != TokenMalformed {
		t.Fatalf("over-limit status = %q", parsed.Status)
	}
}
