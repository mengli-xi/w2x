package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
)

// UnknownFieldError 表示对象里出现与目标 struct json tag 不逐字节相等的 key。
//
// encoding/json 的字段匹配是大小写不敏感的（`{"SchemaVersion":2}` 会被写进 `schemaVersion`），这与
// 精确 wire schema 不符：同一个文档可以因大小写不同解析出不同字段，甚至覆盖已校验的版本号。本包因此
// 先按目标类型做一次“key 必须逐字节等于 json tag/字段名”的校验，再交给 encoding/json 解码。
//
// 错误文本沿用 encoding/json 的 `unknown field "..."` 形状，上层（如 internal/session）可以复用同一
// 提取逻辑把它折算成稳定 reason。
type UnknownFieldError struct {
	// Key 是文档里的原始 key（保留大小写，便于诊断）。
	Key string
}

func (e *UnknownFieldError) Error() string {
	return `storage: unknown field "` + e.Key + `"`
}

// jsonUnmarshalerType 用于识别自己负责解析的字段类型。
var jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// jsonSchema 描述一个 JSON 值在目标类型下的合法形状。
type jsonSchema struct {
	// fields 非 nil 表示这是一个 wire struct 对象：key 必须逐字节等于这里的 json tag/字段名。
	fields map[string]reflect.Type
	// dynamic 表示对象的 key 属于数据而不是 wire 字段名（map、interface、实现了 UnmarshalJSON 的
	// 类型）：只做通用重复 key 校验，大小写变体是不同数据 key，不做字段名匹配。
	dynamic bool
	// value 是 dynamic 对象的 value 类型；nil 表示未知（interface 或非字符串 key 的 map）。
	value reflect.Type
}

// validateExactKeys 按目标类型校验 JSON key 与 json tag 逐字节相等。
//
// 目标类型是 map/interface 或自定义 Unmarshaler 时该层不约束 key（由类型自己负责精确匹配），但仍然
// 递归校验其已知 value 类型里的 struct 字段。通用重复 key 与尾随内容已由 validateJSONDocument 处理。
func validateExactKeys(data []byte, target any) error {
	typ := reflect.TypeOf(target)
	if typ == nil || typ.Kind() != reflect.Pointer {
		// 非法目标由 encoding/json 报错；这里不猜测 schema。
		return nil
	}
	typ = typ.Elem()
	if typ.Kind() == reflect.Interface {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := validateSchemaValue(decoder, typ, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrTrailingContent
	}
	return nil
}

// validateSchemaValue 消费一个 JSON 值，并按元素类型校验嵌套对象 key。
func validateSchemaValue(decoder *json.Decoder, typ reflect.Type, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("storage: JSON nesting too deep")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		// 标量：具体类型是否匹配交给 decoding 阶段，避免与 encoding/json 的类型规则重复实现。
		return nil
	}
	switch delim {
	case '{':
		return validateSchemaObject(decoder, resolveJSONSchema(typ), depth)
	case '[':
		element := sequenceElementType(typ)
		for decoder.More() {
			if element == nil {
				if err := skipSchemaValue(decoder, depth+1); err != nil {
					return err
				}
				continue
			}
			if err := validateSchemaValue(decoder, element, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token() // 消费收尾的 ']'
		return err
	}
	return nil
}

// validateSchemaObject 校验对象 key 并递归校验字段值。
func validateSchemaObject(decoder *json.Decoder, schema jsonSchema, depth int) error {
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("storage: JSON object key is not a string")
		}
		valueType := schema.value
		if schema.fields != nil {
			fieldType, exists := schema.fields[key]
			if !exists {
				return &UnknownFieldError{Key: key}
			}
			valueType = fieldType
		}
		if valueType == nil {
			if err := skipSchemaValue(decoder, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := validateSchemaValue(decoder, valueType, depth+1); err != nil {
			return err
		}
	}
	_, err := decoder.Token() // 消费收尾的 '}'
	return err
}

// skipSchemaValue 在类型未知时消费一个完整 JSON 值。
func skipSchemaValue(decoder *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("storage: JSON nesting too deep")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for decoder.More() {
			if _, err := decoder.Token(); err != nil {
				return err
			}
			if err := skipSchemaValue(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := skipSchemaValue(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	}
	return nil
}

// resolveJSONSchema 解析目标类型的 JSON 对象形状。
func resolveJSONSchema(typ reflect.Type) jsonSchema {
	for typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ == nil || typ.Kind() == reflect.Interface || hasCustomUnmarshaler(typ) {
		return jsonSchema{dynamic: true}
	}
	switch typ.Kind() {
	case reflect.Struct:
		return jsonSchema{fields: structJSONFields(typ)}
	case reflect.Map:
		if typ.Key().Kind() == reflect.String {
			return jsonSchema{dynamic: true, value: typ.Elem()}
		}
		return jsonSchema{dynamic: true}
	default:
		return jsonSchema{dynamic: true}
	}
}

// hasCustomUnmarshaler 判断类型是否自己实现 UnmarshalJSON。
//
// 这类类型的 wire schema 由它自己负责；storage 层不再猜测其字段集合，但仍然会在它内部调用
// DecodeStrictJSON 时重新走精确 key 校验（LockResource 就是这样）。
func hasCustomUnmarshaler(typ reflect.Type) bool {
	return typ.Implements(jsonUnmarshalerType) || reflect.PointerTo(typ).Implements(jsonUnmarshalerType)
}

// sequenceElementType 返回 slice/array 的元素类型；其他类型返回 nil。
func sequenceElementType(typ reflect.Type) reflect.Type {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
		return typ.Elem()
	}
	return nil
}

// structJSONFields 返回 wire struct 允许的 key 集合，按 encoding/json 的字段规则处理 tag 与嵌入。
func structJSONFields(typ reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type)
	collectJSONFields(typ, fields)
	return fields
}

// collectJSONFields 递归收集导出字段；匿名嵌入的 struct（无 tag 名）按 encoding/json 规则提升。
func collectJSONFields(typ reflect.Type, out map[string]reflect.Type) {
	for index := 0; index < typ.NumField(); index++ {
		field := typ.Field(index)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _ := splitJSONTag(tag)
		if name == "" && field.Anonymous {
			embedded := field.Type
			for embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct && !hasCustomUnmarshaler(embedded) {
				collectJSONFields(embedded, out)
				continue
			}
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		if _, exists := out[name]; !exists {
			out[name] = field.Type
		}
	}
}

// splitJSONTag 把 `json:"name,omitempty"` 拆成名字与选项。
func splitJSONTag(tag string) (string, string) {
	if index := strings.Index(tag, ","); index >= 0 {
		return tag[:index], tag[index+1:]
	}
	return tag, ""
}
