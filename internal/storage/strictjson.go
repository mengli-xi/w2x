package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// 严格 JSON 解码使用的稳定错误。
var (
	// ErrUnknownSchemaVersion 表示文档的 schemaVersion 缺失或不是本版本认识的整数。
	//
	// 调用方据此拒绝覆盖：把未来版本的状态当成当前 schema 解析会丢字段，覆盖后即变成静默数据损坏。
	ErrUnknownSchemaVersion = errors.New("storage: unknown schema version")
	// ErrTrailingContent 表示一个 JSON 值之后还有额外内容（包括第二个 JSON 值）。
	ErrTrailingContent = errors.New("storage: trailing content after JSON value")
)

const (
	// maxJSONDepth 限制嵌套深度；owned 状态文件都是扁平对象，超过即为异常文档。
	maxJSONDepth = 32
)

// DuplicateKeyError 表示同一个对象里出现重复 key。
//
// encoding/json 默认只保留最后一个值，这会让“谁覆盖谁”取决于文档顺序；状态与锁 owner 必须拒绝
// 这种歧义文档，而不是猜一个值继续执行。
type DuplicateKeyError struct {
	// Key 是重复出现的字段名。
	Key string
}

func (e *DuplicateKeyError) Error() string {
	return "storage: duplicate JSON key " + e.Key
}

// SchemaVersionError 描述一个本版本不认识的 schemaVersion。
type SchemaVersionError struct {
	// Got 是文档里的原始字面量；字段缺失时为空串。
	Got string
}

func (e *SchemaVersionError) Error() string {
	if e.Got == "" {
		return "storage: missing schema version"
	}
	return "storage: unsupported schema version " + e.Got
}

// Is 让 errors.Is(err, ErrUnknownSchemaVersion) 对缺失和不支持两种情形都成立。
func (e *SchemaVersionError) Is(target error) bool { return target == ErrUnknownSchemaVersion }

// DecodeStrictJSON 严格解码一个 JSON 文档。
//
// 它拒绝未知字段、重复 key、尾随内容和空文档；调用方必须给出与 wire schema 一一对应的目标结构，
// 这样结构体字段集合就是允许的字段集合。key 匹配是逐字节的：encoding/json 自身大小写不敏感，
// 这里先用目标类型做精确 key 校验（见 validateExactKeys），`{"schemaVersion":1,"SchemaVersion":2}`
// 与 `{"SCHEMAVERSION":3}` 都会被拒绝。嵌套 struct、slice/array 里的 struct 同样覆盖；map、
// interface 与实现 UnmarshalJSON 的类型由其自身负责精确匹配。
func DecodeStrictJSON(data []byte, target any) error {
	if err := validateJSONDocument(data); err != nil {
		return err
	}
	if err := validateExactKeys(data, target); err != nil {
		return err
	}
	return decodeStrictBody(data, target)
}

// DecodeVersionedJSON 在严格解码之上要求顶层 schemaVersion 等于支持版本。
//
// schemaVersion 缺失或不是整数同样返回 *SchemaVersionError，调用方不得把它当成旧版本状态继续写回。
func DecodeVersionedJSON(data []byte, target any, supportedVersion int) error {
	if err := validateJSONDocument(data); err != nil {
		return err
	}
	// 先看版本再看字段类型：非整数版本号也应得到 SchemaVersionError，而不是笼统的 JSON 类型错误，
	// 调用方才好据此拒绝覆盖较新的状态。
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	raw, ok := envelope["schemaVersion"]
	if !ok {
		return &SchemaVersionError{}
	}
	var version int
	if err := json.Unmarshal(raw, &version); err != nil {
		return &SchemaVersionError{Got: string(raw)}
	}
	if version != supportedVersion {
		return &SchemaVersionError{Got: string(raw)}
	}
	if err := validateExactKeys(data, target); err != nil {
		return err
	}
	return decodeStrictBody(data, target)
}

// validateJSONDocument 做与目标结构无关的文档级校验：非空、无重复 key、无尾随内容。
func validateJSONDocument(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("storage: empty JSON document")
	}
	return rejectDuplicateKeys(data)
}

// decodeStrictBody 关闭未知字段后解码一次完整文档，并确认没有尾随内容。
func decodeStrictBody(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrTrailingContent
	}
	return nil
}

// rejectDuplicateKeys 用 token 流扫描整个文档，发现任意层级对象里的重复 key。
func rejectDuplicateKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := walkJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrTrailingContent
	}
	return nil
}

// walkJSONValue 递归消费一个完整 JSON 值，并在每个对象里检测重复 key。
func walkJSONValue(decoder *json.Decoder, depth int) error {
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
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("storage: JSON object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return &DuplicateKeyError{Key: key}
			}
			seen[key] = struct{}{}
			if err := walkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token() // 消费收尾的 '}'
		return err
	case '[':
		for decoder.More() {
			if err := walkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token() // 消费收尾的 ']'
		return err
	}
	return nil
}
