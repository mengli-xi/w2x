package composer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"regexp"
	"unicode/utf8"

	"w2x/internal/traffic/capture"
)

// headerNameToken 是 RFC 7230 token；Whistle 的 header 名与 rawHeaderNames 都必须匹配它。
var headerNameToken = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

// parseEnvelope 解析一次 composer JSON 回包。
//
// 形状来自 contracts/whistle-2.10.9-composer.md §2：wait 模式必须有 res；no-wait 模式只有
// `{"ec":0}` 的 dispatch ack，请求仍然真实发出。ec 非 0 是 Whistle 明确拒绝，与“回包无法解析”
// 分成两个原因，调用方才能分别映射。
func parseEnvelope(body []byte, wait bool, limits capture.Limits) (Result, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return Result{}, responseInvalid("$")
	}
	ecRaw, ok := envelope["ec"]
	if !ok {
		return Result{}, NewError(ReasonRejected, "$.ec")
	}
	var ec float64
	if string(ecRaw) == "null" || json.Unmarshal(ecRaw, &ec) != nil || ec != 0 {
		return Result{}, NewError(ReasonRejected, "$.ec")
	}
	if !wait {
		return Result{Mode: ModeNoWait}, nil
	}

	resRaw := envelope["res"]
	if !isJSONObject(resRaw) {
		return Result{}, responseInvalid("$.res")
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return Result{}, responseInvalid("$.res")
	}
	statusCode, ok := parseStatusCode(res["statusCode"])
	if !ok {
		return Result{}, responseInvalid("$.res.statusCode")
	}
	headers, err := parseHeaderBlock(res["headers"], res["rawHeaderNames"], limits.Headers, "$.res.headers")
	if err != nil {
		return Result{}, err
	}
	trailers, err := parseHeaderBlock(res["trailers"], res["rawTrailerNames"], limits.Headers, "$.res.trailers")
	if err != nil {
		return Result{}, err
	}
	contentType := contentHeader(headers)
	responseBody, err := parseResponseBody(res, limits)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Mode:       ModeWait,
		StatusCode: statusCode,
		Response: capture.Message{
			Headers:     headers,
			Trailers:    trailers,
			Body:        responseBody,
			ContentType: contentType,
		},
	}, nil
}

// parseStatusCode 接受 100–999 的整数值。
//
// Whistle 快速回包会给出数字；字符串或越界值说明回包不是契约形状，不能降级成 0。
func parseStatusCode(raw json.RawMessage) (int, bool) {
	if raw == nil || string(raw) == "null" {
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) {
		return 0, false
	}
	code := int(value)
	if code < 100 || code > 999 {
		return 0, false
	}
	return code, true
}

// parseHeaderBlock 解析一侧 headers/trailers。
//
// `headers:""` 是契约 §2.5 的 composer 内部错误形状，解析成 unavailable；缺失/null 同样是
// unavailable。字符串形式只接受空串：其他字符串没有任何契约依据。对象按 JSON 观察顺序保留条目，
// 数组值展开成多条 entry。
func parseHeaderBlock(
	raw json.RawMessage,
	rawNamesRaw json.RawMessage,
	limits capture.HeaderLimits,
	path string,
) (capture.HeaderBlock, error) {
	unavailable := capture.HeaderBlock{State: capture.HeaderUnavailable, Entries: []capture.HeaderEntry{}, Truncated: false}
	if raw == nil || string(raw) == "null" {
		return unavailable, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if text == "" {
			return unavailable, nil
		}
		return capture.HeaderBlock{}, responseInvalid(path)
	}
	object, ok := decodeHeaderObject(raw)
	if !ok {
		return capture.HeaderBlock{}, responseInvalid(path)
	}
	rawNames := map[string]string{}
	if rawNamesRaw != nil && string(rawNamesRaw) != "null" {
		if !isJSONObject(rawNamesRaw) {
			return capture.HeaderBlock{}, responseInvalid(path + ".rawNames")
		}
		if err := json.Unmarshal(rawNamesRaw, &rawNames); err != nil {
			return capture.HeaderBlock{}, responseInvalid(path + ".rawNames")
		}
	}

	entries := make([]capture.HeaderEntry, 0, len(object.keys))
	blockBytes := 0
	truncated := false
outer:
	for _, observedName := range object.keys {
		if !headerNameToken.MatchString(observedName) {
			return capture.HeaderBlock{}, responseInvalid(path)
		}
		if len(entries) >= limits.EntriesPerSide {
			truncated = true
			break
		}
		values, ok := headerValues(object.values[observedName])
		if !ok {
			return capture.HeaderBlock{}, responseInvalid(path)
		}
		name := lowerASCII(observedName)
		originalName := observedName
		if candidate, present := rawNames[name]; present {
			originalName = candidate
		} else if candidate, present := rawNames[observedName]; present {
			originalName = candidate
		}
		if !headerNameToken.MatchString(originalName) {
			return capture.HeaderBlock{}, responseInvalid(path + ".rawNames")
		}
		nameBytes := len(name)
		originalBytes := len(originalName)
		if nameBytes > limits.NameBytes || originalBytes > limits.NameBytes {
			truncated = true
			break
		}
		for _, value := range values {
			if len(entries) >= limits.EntriesPerSide {
				truncated = true
				break outer
			}
			valueBytes := len(value)
			entryBytes := nameBytes + 4 + valueBytes
			if valueBytes > limits.ValueBytes || blockBytes+entryBytes > limits.BlockBytesPerSide {
				truncated = true
				break outer
			}
			entries = append(entries, capture.HeaderEntry{Name: name, OriginalName: originalName, Value: value})
			blockBytes += entryBytes
		}
	}
	return capture.HeaderBlock{State: capture.HeaderAvailable, Entries: entries, Truncated: truncated}, nil
}

// headerObject 是按 JSON 观察顺序保留 key 的对象视图。
//
// Go 的 map 不保留顺序，而 header 条目的截断语义是“保留观察顺序的完整前缀”，因此必须显式
// 记录 key 顺序。重复 key 按 JSON 解析惯例保留首次位置、最后一次取值。
type headerObject struct {
	keys   []string
	values map[string]json.RawMessage
}

// decodeHeaderObject 按顺序解析一个 JSON 对象。
func decodeHeaderObject(raw json.RawMessage) (headerObject, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return headerObject{}, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return headerObject{}, false
	}
	object := headerObject{values: map[string]json.RawMessage{}}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return headerObject{}, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return headerObject{}, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return headerObject{}, false
		}
		if _, duplicate := object.values[key]; !duplicate {
			object.keys = append(object.keys, key)
		}
		object.values[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return headerObject{}, false
	}
	return object, true
}

// headerValues 把一个 header 值解析成字符串列表。
//
// Composer 的 headers 对象值是字符串或字符串数组；null、数字、对象都没有契约依据。
func headerValues(raw json.RawMessage) ([]string, bool) {
	if raw == nil || string(raw) == "null" {
		return nil, false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, true
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false
	}
	values := make([]string, 0, len(list))
	for _, item := range list {
		var value string
		if err := json.Unmarshal(item, &value); err != nil {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

// contentHeader 返回响应 headers 里的 content-type 值。
func contentHeader(block capture.HeaderBlock) *string {
	for _, entry := range block.Entries {
		if entry.Name == "content-type" {
			value := entry.Value
			return &value
		}
	}
	return nil
}

// parseResponseBody 按契约 §2 的优先级解析响应正文：base64 优先，其次文本 body，最后 absent。
//
// base64 有效长度超过 2 MiB 时是 composer 提前回包：只保留前缀、state=truncated、totalBytes=null。
// `headers:""` 分支的 body 是错误栈文本，按 available 返回，并由上层作为 502 结果输出。
func parseResponseBody(res map[string]json.RawMessage, limits capture.Limits) (capture.Body, error) {
	base64Raw := res["base64"]
	if base64Raw != nil && string(base64Raw) != "null" {
		var encoded string
		if err := json.Unmarshal(base64Raw, &encoded); err != nil {
			return capture.Body{}, responseInvalid("$.res.base64")
		}
		decoded, ok := decodeCanonicalBase64(encoded)
		if !ok {
			return capture.Body{}, responseInvalid("$.res.base64")
		}
		return boundedBody(decoded, limits.BodyBytesPerSide, len(decoded) > EarlyResponseBytes), nil
	}
	bodyRaw := res["body"]
	if bodyRaw != nil && string(bodyRaw) != "null" {
		var text string
		if err := json.Unmarshal(bodyRaw, &text); err != nil {
			return capture.Body{}, responseInvalid("$.res.body")
		}
		data := []byte(text)
		return boundedBody(data, limits.BodyBytesPerSide, false), nil
	}
	return capture.Body{State: capture.BodyAbsent}, nil
}

// boundedBody 把已解码字节裁剪成 capture 认可的正文事实。
//
// early 为 true 表示 Whistle 提前回包：即使字节数未超过 3 MiB，也只能证明前缀，totalBytes 必须
// 为 null。超过 3 MiB 时按 capture 规则保留前缀并最多回退 3 字节找回 UTF-8 边界。
func boundedBody(data []byte, maximumBytes int, early bool) capture.Body {
	if len(data) == 0 {
		total := 0
		return capture.Body{
			State:       capture.BodyEmpty,
			Payload:     &capture.BodyPayload{Bytes: []byte{}, UTF8: true},
			StoredBytes: 0,
			TotalBytes:  &total,
		}
	}
	if len(data) <= maximumBytes {
		total := len(data)
		var totalPtr *int = &total
		state := capture.BodyAvailable
		if early {
			state = capture.BodyTruncated
			totalPtr = nil
		}
		return capture.Body{
			State:       state,
			Payload:     &capture.BodyPayload{Bytes: data, UTF8: utf8.Valid(data)},
			StoredBytes: len(data),
			TotalBytes:  totalPtr,
		}
	}
	prefix := truncateUTF8(data, maximumBytes)
	total := len(data)
	var totalPtr *int = &total
	if early {
		totalPtr = nil
	}
	return capture.Body{
		State:       capture.BodyTruncated,
		Payload:     &capture.BodyPayload{Bytes: prefix, UTF8: utf8.Valid(prefix)},
		StoredBytes: len(prefix),
		TotalBytes:  totalPtr,
	}
}

// truncateUTF8 按字节切到上限，再最多回退 3 字节找回合法 UTF-8 边界。
//
// 切点最多毁掉一个字符（UTF-8 单字符最长 4 字节）。回退不能把前缀削到 0：truncated 的存储
// 不变量要求 storedBytes 非零。
func truncateUTF8(source []byte, maximumBytes int) []byte {
	cut := maximumBytes
	if cut > len(source) {
		cut = len(source)
	}
	for back := 0; back <= 3; back++ {
		kept := cut - back
		if kept <= 0 {
			break
		}
		if utf8.Valid(source[:kept]) {
			prefix := make([]byte, kept)
			copy(prefix, source[:kept])
			return prefix
		}
	}
	prefix := make([]byte, cut)
	copy(prefix, source[:cut])
	return prefix
}

// decodeCanonicalBase64 只接受 canonical base64。
//
// 非 canonical 编码（错误 padding、尾随比特非零）意味着字节无法信任；重编码比较是唯一不依赖
// 实现细节的判据。
func decodeCanonicalBase64(value string) ([]byte, bool) {
	if len(value)%4 != 0 {
		return nil, false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return nil, false
	}
	if base64.StdEncoding.EncodeToString(decoded) != value {
		return nil, false
	}
	return decoded, true
}

// isJSONObject 判断 raw 是否是一个非 null 的 JSON 对象。
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && string(trimmed) != "null"
}

// lowerASCII 只折叠 ASCII 大写；header 名按 RFC 7230 就是 ASCII token。
func lowerASCII(value string) string {
	out := []byte(value)
	for index, char := range out {
		if char >= 'A' && char <= 'Z' {
			out[index] = char + ('a' - 'A')
		}
	}
	return string(out)
}
