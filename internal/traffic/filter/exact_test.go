package filter

import (
	"context"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
)

// TestParseExactPatterns 固定 ADR 0021 的列表文法；引号不放宽 method/status 的约束。
func TestParseExactPatterns(t *testing.T) {
	valid := []string{
		"m:post", "m:get,post", "s:500", "s:5xx", "s:500,502", "s:4xx,500",
		"s:1xx,9XX", "s:100,999", `m:"PoSt"`, `m:'get,post'`, `s:"4xX,500"`,
		"m:!#$%&'*+-.^_`|~0123456789AZaz", "m:M-SEARCH", "m:get && s:2xx", `m:"&&"`, `m:"||"`,
		"m:/po st/i", "s:/^50/", // 正则仍按原文法处理。
	}
	for _, source := range valid {
		t.Run(source, func(t *testing.T) {
			if _, err := Parse(source); err != nil {
				t.Fatalf("Parse(%q): %v", source, err)
			}
		})
	}
	invalid := []struct{ source, field, value string }{
		{"s:50", "status", "50"}, {"s:5", "status", "5"},
		{"s:5xxx", "status", "5xxx"}, {"s:600x", "status", "600x"},
		{"m:", "method", ""}, {"m:get,", "method", "get,"},
		{`m:"po st"`, "method", "po st"}, {`m:""`, "method", ""},
		{"m:,get", "method", ",get"}, {"m:get,,post", "method", "get,,post"},
		{"m:po/st", "method", "po/st"}, {"m:获取", "method", "获取"},
		{"m:post@", "method", "post@"}, {"m:K", "method", "K"},
		{"s:", "status", ""}, {"s:099", "status", "099"}, {"s:0xx", "status", "0xx"},
		{"s:1000", "status", "1000"}, {"s:5x", "status", "5x"}, {"s:xx5", "status", "xx5"},
		{"s:500,", "status", "500,"}, {"s:,500", "status", ",500"},
		{"s:500,,502", "status", "500,,502"}, {`s:"50"`, "status", "50"}, {`s:"20"`, "status", "20"},
		{`s:"5xx, 500"`, "status", "5xx, 500"}, {"m:\"get\tpost\"", "method", "get\tpost"},
		{"m:\"get\u00a0post\"", "method", "get\u00a0post"},
		{"m: post", "method", " post"}, {"m:get, post", "method", "get, post"},
		{"s:500, 502", "status", "500, 502"}, {"s:5 00", "status", "5 00"},
		{"m: get && s:200", "method", " get"}, {"m:\t", "method", "\t"},
		{"m:get:post", "method", "get:post"},
	}
	for _, tc := range invalid {
		t.Run(tc.source, func(t *testing.T) {
			_, err := Parse(tc.source)
			stable := requireCode(t, err, CodeSyntaxInvalid)
			if stable.Category != protocol.CategoryUsage || stable.Category.ExitCode() != protocol.ExitUsage {
				t.Fatalf("not usage/exit 2: %+v", stable)
			}
			if stable.Details["field"] != tc.field || stable.Details["value"] != tc.value || stable.Details["expected"] == "" || stable.Details["expected"] == nil {
				t.Fatalf("details = %#v, want field=%q value=%q and expected syntax", stable.Details, tc.field, tc.value)
			}
		})
	}
}

// TestEvaluateExactPatterns 同时覆盖 search 的累计预算入口与 wait 的无累计预算入口。
func TestEvaluateExactPatterns(t *testing.T) {
	cases := []struct {
		source string
		field  Field
		value  FieldValue
		want   Truth
	}{
		{"m:post", FieldMethod, AvailableField("pOsT"), TruthTrue},
		{`m:"PoSt"`, FieldMethod, AvailableField("POST"), TruthTrue},
		{`m:"pos"`, FieldMethod, AvailableField("POST"), TruthFalse},
		{"m:pos", FieldMethod, AvailableField("POST"), TruthFalse},
		{"m:post", FieldMethod, AvailableField("XPOST"), TruthFalse},
		{"m:get,post", FieldMethod, AvailableField("POST"), TruthTrue},
		{`m:"get,post"`, FieldMethod, AvailableField("GET"), TruthTrue},
		{"m:get,post", FieldMethod, AvailableField("PUT"), TruthFalse},
		{"m:k", FieldMethod, AvailableField("K"), TruthFalse},
		{"s:500", FieldStatus, AvailableField("500"), TruthTrue},
		{`s:"500"`, FieldStatus, AvailableField("500"), TruthTrue},
		{`s:"500"`, FieldStatus, AvailableField("1500"), TruthFalse},
		{"s:500", FieldStatus, AvailableField("1500"), TruthFalse},
		{"s:500,502", FieldStatus, AvailableField("502"), TruthTrue},
		{"s:500,502", FieldStatus, AvailableField("501"), TruthFalse},
		{`s:"4xx,500"`, FieldStatus, AvailableField("404"), TruthTrue},
		{"s:4xx,500", FieldStatus, AvailableField("500"), TruthTrue},
		{"s:4xx,500", FieldStatus, AvailableField("501"), TruthFalse},
		{"s:5xx", FieldStatus, AvailableField("499"), TruthFalse},
		{"s:5xX", FieldStatus, AvailableField("500"), TruthTrue},
		{"s:5XX", FieldStatus, AvailableField("599"), TruthTrue},
		{"s:5xx", FieldStatus, AvailableField("600"), TruthFalse},
		{"s:1xx,9xx", FieldStatus, AvailableField("100"), TruthTrue},
		{"s:1xx,9xx", FieldStatus, AvailableField("999"), TruthTrue},
		{"s:5xx", FieldStatus, AvailableField("5xx"), TruthFalse},
		{"s:5xx", FieldStatus, AvailableField("5ab"), TruthFalse},
		{"s:5xx", FieldStatus, AvailableField("aborted (502)"), TruthFalse},
		{"s:5xx", FieldStatus, AvailableField("captureError"), TruthFalse},
		{"s:5xx", FieldStatus, AvailableField("0500"), TruthFalse},
		{"m:post", FieldMethod, UnavailableField(), TruthUnknown},
		{"s:5xx", FieldStatus, UnavailableField(), TruthUnknown},
		{"m:post", FieldMethod, TruncatedField("POST"), TruthUnknown},
		{"m:/pos/i", FieldMethod, AvailableField("XPOST"), TruthTrue},
		{"s:/50/", FieldStatus, AvailableField("500"), TruthTrue},
	}
	for _, tc := range cases {
		t.Run(tc.source+"/"+tc.value.Text+"/"+string(tc.want), func(t *testing.T) {
			compiled, err := Compile(tc.source, Options{})
			if err != nil {
				t.Fatal(err)
			}
			fields := testFields{tc.field: tc.value}
			for _, budget := range []*EvaluationBudget{nil, NewEvaluationBudget(5 * time.Second)} {
				got, err := compiled.EvaluateWithBudget(context.Background(), fields, budget)
				if err != nil || got.Value != tc.want {
					t.Fatalf("evaluation = %+v, %v, want %s", got, err, tc.want)
				}
				if tc.want == TruthUnknown && (len(got.UnknownFields) != 1 || got.UnknownFields[0] != tc.field) {
					t.Fatalf("unknown fields = %v", got.UnknownFields)
				}
			}
		})
	}
}

// TestMethodTchar 覆盖 RFC 9110 的完整 ASCII 字符边界，避免把标点或控制字符误收进 token。
func TestMethodTchar(t *testing.T) {
	for c := byte(0); c < 128; c++ {
		value := string([]byte{c})
		want := strings.ContainsRune("!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", rune(c))
		if got := validMethodToken(value); got != want {
			t.Fatalf("tchar(%q) = %v, want %v", value, got, want)
		}
	}
}
