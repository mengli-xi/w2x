package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Format 是输出格式。json 是普通命令默认值；ndjson 只用于流式命令；text 面向人读。
type Format string

const (
	FormatJSON   Format = "json"
	FormatNDJSON Format = "ndjson"
	FormatText   Format = "text"
)

// ParseFormat 校验格式字符串。
func ParseFormat(s string) (Format, bool) {
	switch Format(s) {
	case FormatJSON, FormatNDJSON, FormatText:
		return Format(s), true
	}
	return "", false
}

// 字段顺序就是 wire 输出顺序，不要调整。
type successEnvelope struct {
	ProtocolVersion int         `json:"protocolVersion"`
	OK              bool        `json:"ok"`
	Command         *Descriptor `json:"command"`
	Data            any         `json:"data"`
	Warnings        []Warning   `json:"warnings"`
	Hints           []Hint      `json:"hints"`
	Meta            Object      `json:"meta"`
}

type errorEnvelope struct {
	ProtocolVersion int         `json:"protocolVersion"`
	OK              bool        `json:"ok"`
	Command         *Descriptor `json:"command"`
	Error           *Error      `json:"error"`
	Warnings        []Warning   `json:"warnings"`
	Hints           []Hint      `json:"hints"`
	Meta            Object      `json:"meta"`
}

type startEvent struct {
	ProtocolVersion int         `json:"protocolVersion"`
	Type            string      `json:"type"`
	Command         *Descriptor `json:"command"`
	Meta            Object      `json:"meta"`
}

type itemEvent struct {
	ProtocolVersion int         `json:"protocolVersion"`
	Type            string      `json:"type"`
	Command         *Descriptor `json:"command"`
	Index           int         `json:"index"`
	Data            any         `json:"data"`
}

type endEvent struct {
	ProtocolVersion int         `json:"protocolVersion"`
	Type            string      `json:"type"`
	Command         *Descriptor `json:"command"`
	OK              bool        `json:"ok"`
	Error           *Error      `json:"error,omitempty"`
	Warnings        []Warning   `json:"warnings"`
	Hints           []Hint      `json:"hints"`
	Meta            Object      `json:"meta"`
}

type errorEvent struct {
	ProtocolVersion int         `json:"protocolVersion"`
	Type            string      `json:"type"`
	Command         *Descriptor `json:"command"`
	Error           *Error      `json:"error"`
	Warnings        []Warning   `json:"warnings"`
	Hints           []Hint      `json:"hints"`
	Meta            Object      `json:"meta"`
}

// Writer 负责把结果和错误写到 stdout/stderr，是唯一允许写这两个流的组件。
//
// 成功结果写 stdout，命令开始前的错误写 stderr。流式命令开始之后的失败只写进 stdout 的 failed end，
// 不再往 stderr 重复终态。写失败返回 CLI_OUTPUT_FAILED，调用方据此给出退出码，不保证最后一帧送达。
type Writer struct {
	Stdout io.Writer
	Stderr io.Writer
	Format Format
	Pretty bool
}

// WriteUnary 输出单结果命令的成功 envelope。text 格式由调用方给出已渲染好的文本。
func (w *Writer) WriteUnary(cmd Descriptor, data any, warnings []Warning, hints []Hint, text string) error {
	if w.Format == FormatText {
		return w.write(w.Stdout, []byte(ensureNewline(text)))
	}
	return w.writeJSON(w.Stdout, successEnvelope{
		ProtocolVersion: Version, OK: true, Command: &cmd, Data: data,
		Warnings: nonNil(warnings), Hints: nonNil(hints), Meta: Object{},
	})
}

// WriteCollection 输出可收集 stream 命令的 JSON 成功 envelope。
//
// data 一定是数组（没有 item 时为空数组），meta 由框架填写 count/partial；
// 调用方不要把 items 再包一层。
func (w *Writer) WriteCollection(cmd Descriptor, items []any, warnings []Warning, hints []Hint, meta Object) error {
	if items == nil {
		items = []any{}
	}
	return w.writeJSON(w.Stdout, successEnvelope{
		ProtocolVersion: Version, OK: true, Command: &cmd, Data: items,
		Warnings: nonNil(warnings), Hints: nonNil(hints), Meta: nonNilObject(meta),
	})
}

// WriteError 输出命令开始前（或单结果命令）的错误。cmd 为 nil 表示还没解析到具体命令。
func (w *Writer) WriteError(cmd *Descriptor, e *Error, warnings []Warning, hints []Hint) error {
	switch w.Format {
	case FormatText:
		var b bytes.Buffer
		fmt.Fprintf(&b, "Error [%s]: %s\n", e.Code, e.Message)
		if len(e.Details) > 0 {
			details, err := marshal(e.Details, false)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "Details: %s\n", details)
		}
		for _, h := range hints {
			fmt.Fprintf(&b, "Hint [%s]: %s\n", h.Code, h.Message)
		}
		return w.write(w.Stderr, b.Bytes())
	case FormatNDJSON:
		return w.writeJSON(w.Stderr, errorEvent{
			ProtocolVersion: Version, Type: "error", Command: cmd, Error: e,
			Warnings: nonNil(warnings), Hints: nonNil(hints), Meta: Object{},
		})
	default:
		return w.writeJSON(w.Stderr, errorEnvelope{
			ProtocolVersion: Version, OK: false, Command: cmd, Error: e,
			Warnings: nonNil(warnings), Hints: nonNil(hints), Meta: Object{},
		})
	}
}

// Stream 开始一个流式输出。调用方必须且只能调用一次 End。
func (w *Writer) Stream(cmd Descriptor) *Stream {
	return &Stream{w: w, cmd: cmd}
}

// Stream 是一次流式命令的输出状态，只在 NDJSON/text 下使用。
//
// 每一帧直接写到底层流，不在进程内缓冲，ready 这类帧写完即对调用方可见。
// 不是并发安全的：同一个命令只应有一个 goroutine 负责输出。
type Stream struct {
	w       *Writer
	cmd     Descriptor
	started bool
	ended   bool
	index   int
}

// Start 写 start 帧。text 格式不输出 start。
func (s *Stream) Start(meta Object) error {
	s.started = true
	if s.w.Format == FormatText {
		return nil
	}
	return s.w.writeJSON(s.w.Stdout, startEvent{
		ProtocolVersion: Version, Type: "start", Command: &s.cmd, Meta: nonNilObject(meta),
	})
}

// Item 写一条 item 帧，index 自动递增。text 格式输出调用方渲染好的文本。
func (s *Stream) Item(data any, text string) error {
	if s.ended {
		return NewError(CategoryInternal, CodeInternal, "Stream item written after end", nil)
	}
	idx := s.index
	s.index++
	if s.w.Format == FormatText {
		return s.w.write(s.w.Stdout, []byte(ensureNewline(text)))
	}
	return s.w.writeJSON(s.w.Stdout, itemEvent{
		ProtocolVersion: Version, Type: "item", Command: &s.cmd, Index: idx, Data: data,
	})
}

// Count 返回已写出的 item 数。
func (s *Stream) Count() int { return s.index }

// WriteText 在 text 格式下写一段已经渲染好的文本（例如空集合占位与外层注解）。
//
// 它不产生 item，也不增加 count；其它格式直接忽略，避免 JSON/NDJSON 出现裸文本。
func (s *Stream) WriteText(text string) error {
	if s.ended || s.w.Format != FormatText || text == "" {
		return nil
	}
	return s.w.write(s.w.Stdout, []byte(ensureNewline(text)))
}

// End 写唯一的终态帧。e 非 nil 表示失败。重复调用是框架 bug，直接报 internal。
func (s *Stream) End(e *Error, warnings []Warning, hints []Hint, meta Object) error {
	if s.ended {
		return NewError(CategoryInternal, CodeInternal, "Stream ended twice", nil)
	}
	s.ended = true
	if s.w.Format == FormatText {
		if e != nil {
			return s.w.write(s.w.Stdout, []byte(fmt.Sprintf("Error [%s]: %s\n", e.Code, e.Message)))
		}
		return nil
	}
	return s.w.writeJSON(s.w.Stdout, endEvent{
		ProtocolVersion: Version, Type: "end", Command: &s.cmd, OK: e == nil, Error: e,
		Warnings: nonNil(warnings), Hints: nonNil(hints), Meta: nonNilObject(meta),
	})
}

// Ended 报告 End 是否已经调用过。
func (s *Stream) Ended() bool { return s.ended }

func (w *Writer) writeJSON(dst io.Writer, v any) error {
	b, err := marshal(v, w.Pretty && w.Format == FormatJSON)
	if err != nil {
		return err
	}
	return w.write(dst, append(b, '\n'))
}

func (w *Writer) write(dst io.Writer, b []byte) error {
	if _, err := dst.Write(b); err != nil {
		return Wrap(err, CategoryOutput, CodeOutputFailed, "Failed to write command output", nil)
	}
	return nil
}

// marshal 关闭 HTML 转义，让 < > & 原样输出。
// NaN/Inf 等非法值在这里报 internal，不会输出半截 JSON。
func marshal(v any, pretty bool) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, Wrap(err, CategoryInternal, CodeInternal, "Output value is not valid JSON", nil)
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func nonNilObject(o Object) Object {
	if o == nil {
		return Object{}
	}
	return o
}

func ensureNewline(s string) string {
	if s == "" || s[len(s)-1] != '\n' {
		return s + "\n"
	}
	return s
}
