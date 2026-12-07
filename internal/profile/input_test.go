package profile

import (
	"testing"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

type inputFiles struct {
	bytes   []byte
	err     error
	maximum int
}

func (f *inputFiles) Read(_ string, maximum int) ([]byte, error) {
	f.maximum = maximum
	return f.bytes, f.err
}
func TestProfileInputFilesUseExistingLimitsAndErrors(t *testing.T) {
	f := &inputFiles{bytes: []byte(`{"z":"z","a":"a"}`)}
	set, err := ParseApplyFile(f, "rules.json")
	if err != nil || f.maximum != config.DefaultLimits().Rules.ApplyFileBytes {
		t.Fatalf("apply boundary: %+v %v", set, err)
	}
	f.err = config.ErrInputFileTooLarge
	_, err = ParseApplyFile(f, "rules.json")
	code(t, err, "RULE_LIMIT_EXCEEDED")
	file := "value.txt"
	_, err = ReadValueContent(f, nil, &file)
	code(t, err, "VALUE_LIMIT_EXCEEDED")
	if f.maximum != config.DefaultLimits().Values.ValueBytes {
		t.Fatal("wrong file limit")
	}
	f.err = protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "File unreadable", protocol.Object{"reason": "permission-denied"})
	_, err = ReadValueContent(f, nil, &file)
	code(t, err, protocol.CodeArgumentInvalid)
	value := ""
	result, err := ReadValueContent(f, &value, nil)
	if err != nil || result != "" {
		t.Fatal("explicit empty positional rejected")
	}
	_, err = ReadValueContent(f, nil, nil)
	code(t, err, protocol.CodeArgumentInvalid)
	_, err = ReadValueContent(f, &value, &file)
	code(t, err, protocol.CodeArgumentInvalid)
}
