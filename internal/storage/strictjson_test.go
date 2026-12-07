package storage

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// strictFixture 是严格解码的测试目标结构；字段集合就是允许的字段集合。
type strictFixture struct {
	SchemaVersion int    `json:"schemaVersion"`
	Name          string `json:"name"`
}

func TestDecodeStrictJSON(t *testing.T) {
	var valid strictFixture
	if err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"ios"}`), &valid); err != nil {
		t.Fatalf("valid document: %v", err)
	}
	if valid.SchemaVersion != 1 || valid.Name != "ios" {
		t.Fatalf("decoded = %+v", valid)
	}
	var withWhitespace strictFixture
	if err := DecodeStrictJSON([]byte(" {\"schemaVersion\":1,\"name\":\"ios\"}\n\t"), &withWhitespace); err != nil {
		t.Fatalf("whitespace padded document: %v", err)
	}
}

func TestDecodeStrictJSONRejectsUnknownField(t *testing.T) {
	var target strictFixture
	err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"ios","extra":true}`), &target)
	if err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestDecodeStrictJSONRejectsDuplicateKey(t *testing.T) {
	var target strictFixture
	err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"a","name":"b"}`), &target)
	var duplicate *DuplicateKeyError
	if !errors.As(err, &duplicate) || duplicate.Key != "name" {
		t.Fatalf("err = %v", err)
	}
	// 嵌套对象里的重复 key 同样必须拒绝。
	var nested struct {
		Inner map[string]any `json:"inner"`
	}
	nestedErr := DecodeStrictJSON([]byte(`{"inner":{"a":1,"a":2}}`), &nested)
	if !errors.As(nestedErr, &duplicate) || duplicate.Key != "a" {
		t.Fatalf("nested err = %v", nestedErr)
	}
}

func TestDecodeStrictJSONRejectsTrailingContent(t *testing.T) {
	var target strictFixture
	if err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"ios"} {"schemaVersion":1}`), &target); !errors.Is(err, ErrTrailingContent) {
		t.Fatalf("err = %v", err)
	}
	if err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"ios"}garbage`), &target); err == nil {
		t.Fatal("trailing garbage accepted")
	}
	if err := DecodeStrictJSON(nil, &target); err == nil {
		t.Fatal("empty document accepted")
	}
}

func TestDecodeVersionedJSON(t *testing.T) {
	var target strictFixture
	if err := DecodeVersionedJSON([]byte(`{"schemaVersion":1,"name":"ios"}`), &target, 1); err != nil {
		t.Fatalf("supported version: %v", err)
	}
	err := DecodeVersionedJSON([]byte(`{"schemaVersion":2,"name":"ios"}`), &target, 1)
	if !errors.Is(err, ErrUnknownSchemaVersion) {
		t.Fatalf("unknown version err = %v", err)
	}
	var versionErr *SchemaVersionError
	if !errors.As(err, &versionErr) || versionErr.Got != "2" {
		t.Fatalf("schema version error = %+v", versionErr)
	}
	if err := DecodeVersionedJSON([]byte(`{"name":"ios"}`), &target, 1); !errors.Is(err, ErrUnknownSchemaVersion) {
		t.Fatalf("missing version err = %v", err)
	}
	if err := DecodeVersionedJSON([]byte(`{"schemaVersion":"1","name":"ios"}`), &target, 1); !errors.Is(err, ErrUnknownSchemaVersion) {
		t.Fatalf("string version err = %v", err)
	}
}

func TestDecodeStrictJSONRejectsDeepNesting(t *testing.T) {
	depth := maxJSONDepth + 5
	document := make([]byte, 0, depth*2+2)
	for index := 0; index < depth; index++ {
		document = append(document, '[')
	}
	for index := 0; index < depth; index++ {
		document = append(document, ']')
	}
	var target any
	if err := DecodeStrictJSON(document, &target); err == nil {
		t.Fatal("deep nesting accepted")
	}
}

// strictOuter 是嵌套/slice/自定义类型覆盖用的目标结构。
type strictOuter struct {
	SchemaVersion int                      `json:"schemaVersion"`
	Inner         strictFixture            `json:"inner"`
	Items         []strictFixture          `json:"items"`
	ByName        map[string]string        `json:"byName"`
	MapStruct     map[string]strictFixture `json:"mapStruct"`
	Custom        lenientValue             `json:"custom"`
}

// lenientValue 自己负责解析：storage 层不约束它的内部字段（文档要求自定义类型自行精确匹配）。
type lenientValue struct {
	Name string `json:"name"`
}

func (v *lenientValue) UnmarshalJSON(data []byte) error {
	type plain lenientValue
	return json.Unmarshal(data, (*plain)(v))
}

func TestDecodeStrictJSONRejectsCaseVariantFields(t *testing.T) {
	// encoding/json 本身大小写不敏感；wire schema 必须逐字节匹配 json tag。
	var target struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"SchemaVersion":2}`), &target)
	var unknown *UnknownFieldError
	if !errors.As(err, &unknown) || unknown.Key != "SchemaVersion" {
		t.Fatalf("mixed-case document err = %v", err)
	}
	var uppercase *UnknownFieldError
	if err := DecodeStrictJSON([]byte(`{"SCHEMAVERSION":3}`), &target); !errors.As(err, &uppercase) || uppercase.Key != "SCHEMAVERSION" {
		t.Fatalf("upper-case document err = %v", err)
	}
	if err := DecodeVersionedJSON([]byte(`{"schemaVersion":1,"SchemaVersion":2}`), &target, 1); !errors.As(err, &unknown) {
		t.Fatalf("versioned mixed-case document err = %v", err)
	}
	if err := DecodeVersionedJSON([]byte(`{"SCHEMAVERSION":1}`), &target, 1); !errors.Is(err, ErrUnknownSchemaVersion) {
		t.Fatalf("versioned upper-case document err = %v", err)
	}
	// 未知字段诊断文本沿用 encoding/json 形状，session 层的字段名提取可以直接复用。
	if message := uppercase.Error(); !strings.Contains(message, `unknown field "SCHEMAVERSION"`) {
		t.Fatalf("error text = %q", message)
	}
}

func TestDecodeStrictJSONChecksNestedStructsAndSlices(t *testing.T) {
	var target strictOuter
	valid := `{"schemaVersion":1,"inner":{"schemaVersion":1,"name":"ios"},"items":[{"schemaVersion":2,"name":"a"}],"byName":{"A":"1"},"custom":{"Name":"delegated"}}`
	if err := DecodeStrictJSON([]byte(valid), &target); err != nil {
		t.Fatalf("valid document: %v", err)
	}
	// 自定义 Unmarshaler 内部字段由类型自己决定，storage 层委派（lenientValue 接受 Name）。
	if target.Custom.Name != "delegated" {
		t.Fatalf("custom value = %+v", target.Custom)
	}

	var unknown *UnknownFieldError
	cases := map[string]string{
		"nested struct":    `{"schemaVersion":1,"inner":{"SchemaVersion":1}}`,
		"slice element":    `{"schemaVersion":1,"items":[{"Name":"x"}]}`,
		"map value struct": `{"schemaVersion":1,"mapStruct":{"k":{"Name":"x"}}}`,
		"top level":        `{"SchemaVersion":1}`,
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			if err := DecodeStrictJSON([]byte(document), &target); err == nil {
				t.Fatalf("accepted %s", document)
			} else if !errors.As(err, &unknown) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestDecodeStrictJSONKeepsMapKeysCaseSensitive(t *testing.T) {
	// map 的 key 是数据而不是 wire 字段名：大小写变体是不同 key，必须保留；
	// 完全相同的重复 key 仍然是歧义文档，必须拒绝。
	var target struct {
		ByName map[string]string `json:"byName"`
	}
	if err := DecodeStrictJSON([]byte(`{"byName":{"A":"upper","a":"lower"}}`), &target); err != nil {
		t.Fatalf("case-variant map keys: %v", err)
	}
	if target.ByName["A"] != "upper" || target.ByName["a"] != "lower" {
		t.Fatalf("map = %+v", target.ByName)
	}
	duplicate := DecodeStrictJSON([]byte(`{"byName":{"a":"1","a":"2"}}`), &target)
	var duplicateErr *DuplicateKeyError
	if !errors.As(duplicate, &duplicateErr) || duplicateErr.Key != "a" {
		t.Fatalf("duplicate map key err = %v", duplicate)
	}
}

func TestDecodeStrictJSONPromotesEmbeddedStructs(t *testing.T) {
	type embedded struct {
		Name string `json:"name"`
	}
	var target struct {
		SchemaVersion int `json:"schemaVersion"`
		embedded
	}
	if err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"name":"ios"}`), &target); err != nil {
		t.Fatalf("embedded field: %v", err)
	}
	var unknown *UnknownFieldError
	if err := DecodeStrictJSON([]byte(`{"schemaVersion":1,"Name":"ios"}`), &target); !errors.As(err, &unknown) {
		t.Fatalf("embedded case variant err = %v", err)
	}
}
