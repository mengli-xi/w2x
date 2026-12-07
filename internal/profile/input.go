package profile

import (
	"errors"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/protocol"
)

// InputFiles 是复用既有配置输入读取器的窄端口；必须拒绝非普通文件并执行字节上限。
// 生产使用 definition.OSFiles，profile 用例不依赖命令层或 Session 目标。
type InputFiles interface {
	Read(path string, maximum int) ([]byte, error)
}

// ParseApplyFile 在文件边界完整解析规则输入，失败不进入 profile mutation 锁。
func ParseApplyFile(files InputFiles, path string) (rules.Set, error) {
	maximum := config.DefaultLimits().Rules.ApplyFileBytes
	b, err := files.Read(path, maximum)
	if err != nil {
		return rules.Set{}, inputFileError(err, "RULE_LIMIT_EXCEEDED", "applyFileBytes", maximum)
	}
	return rules.ParseApplyJSON(b)
}

// ReadValueContent 解析恰好一个 Value 来源，文件复制内容而不是路径，空 positional 是合法输入。
func ReadValueContent(files InputFiles, value, file *string) (string, error) {
	if (value == nil) == (file == nil) {
		return "", protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Exactly one Value source is required", protocol.Object{"argument": "value|file", "reason": "exactly-one-required"})
	}
	if value != nil {
		return *value, nil
	}
	maximum := config.DefaultLimits().Values.ValueBytes
	b, err := files.Read(*file, maximum)
	if err != nil {
		return "", inputFileError(err, "VALUE_LIMIT_EXCEEDED", "valueBytes", maximum)
	}
	return string(b), nil
}
func inputFileError(err error, code, limit string, maximum int) error {
	if errors.Is(err, config.ErrInputFileTooLarge) {
		return protocol.NewError(protocol.CategoryUsage, code, "Input file exceeds the size limit", protocol.Object{"limit": limit, "maximum": maximum})
	}
	return err
}
