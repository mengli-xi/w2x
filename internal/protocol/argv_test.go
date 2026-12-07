package protocol

import (
	"reflect"
	"testing"
)

// TestApplicationArgvOrNilBuildsRegisteredPath 校验 hint argv 的唯一来源。
func TestApplicationArgvOrNilBuildsRegisteredPath(t *testing.T) {
	argv := ApplicationArgvOrNil([]string{"session", "start"}, "550e8400-e29b-41d4-a716-446655440000", "--port", "8899")
	want := []string{"w2x", "session", "start", "550e8400-e29b-41d4-a716-446655440000", "--port", "8899"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %#v, want %#v", argv, want)
	}
}

// TestApplicationArgvOrNilRejectsInvalidInput 校验非法输入不伪造命令。
func TestApplicationArgvOrNilRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name  string
		path  []string
		extra []string
	}{
		{"empty path segment", []string{"session", ""}, nil},
		{"option-like path segment", []string{"-session"}, nil},
		{"line break in extra", []string{"session", "kill"}, []string{"abc\ndef"}},
		{"empty extra", []string{"session", "kill"}, []string{""}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if argv := ApplicationArgvOrNil(testCase.path, testCase.extra...); argv != nil {
				t.Fatalf("argv = %#v, want nil", argv)
			}
			if command := HintCommandOrNil(testCase.path, testCase.extra...); command != nil {
				t.Fatalf("command = %#v, want nil", command)
			}
		})
	}
}

// TestHintCommandOrNilKeepsStructuredArgv 校验 hint command 保留结构化 argv。
func TestHintCommandOrNilKeepsStructuredArgv(t *testing.T) {
	command := HintCommandOrNil([]string{"session", "kill"}, "550e8400-e29b-41d4-a716-446655440000", "--force")
	if command == nil {
		t.Fatal("command must not be nil for a valid path")
	}
	want := []string{"w2x", "session", "kill", "550e8400-e29b-41d4-a716-446655440000", "--force"}
	if !reflect.DeepEqual(command.Argv, want) {
		t.Fatalf("argv = %#v, want %#v", command.Argv, want)
	}
}
