package config

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// JSONBytes 测量一个值按 w2x canonical JSON 序列化后的 UTF-8 字节数。
//
// canonical JSON 保留 `<`、`>`、`&` 与 U+2028/U+2029 字面量，不采用 `encoding/json` 默认的
// HTML 与行分隔符转义。容量判断按这一固定编码口径计量。
//
// 调用方传入的结构体字段顺序就是 wire 顺序，因此同一个值多次测量结果必然一致。它只做测量，
// 不返回序列化结果；需要写盘时由持久化层用同一形状重新编码。
func JSONBytes(value any) (int, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return 0, err
	}
	// Encoder 成功时总会追加一个换行；它不属于内容。
	document := buffer.Bytes()[:buffer.Len()-1]
	return len(unescapeLineSeparators(document)), nil
}

// unescapeLineSeparators 把 Go JSON 编码器输出的 `\u2028`/`\u2029` 换回字面量。
//
// 不能直接对字节做 ReplaceAll：正文里的字面 `\u2028` 会被编码成 `\\u2028`，朴素替换会从第二个
// 反斜杠开始误命中。这里按 JSON escape 结构扫描，只有单个反斜杠开头的 `\u2028`/`\u2029` 才是
// 编码器为行分隔符写出的转义。
func unescapeLineSeparators(document []byte) []byte {
	if !bytes.Contains(document, []byte(`\u202`)) {
		return document
	}
	output := make([]byte, 0, len(document))
	for index := 0; index < len(document); {
		if document[index] != '\\' {
			output = append(output, document[index])
			index++
			continue
		}
		// `\\` 是字面反斜杠，整体跳过；否则索引会落到第二个反斜杠上，把后续 `u2028`
		// 误当成编码器写出的行分隔符。
		if index+1 < len(document) && document[index+1] == '\\' {
			output = append(output, '\\', '\\')
			index += 2
			continue
		}
		if index+5 < len(document) && document[index+1] == 'u' {
			switch string(document[index+2 : index+6]) {
			case "2028":
				output = utf8.AppendRune(output, '\u2028')
				index += 6
				continue
			case "2029":
				output = utf8.AppendRune(output, '\u2029')
				index += 6
				continue
			}
		}
		output = append(output, document[index])
		index++
	}
	return output
}
