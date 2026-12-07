package capture

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"w2x/internal/whistle/control"
)

// NormalizationReason 是规范化失败的稳定原因码。
type NormalizationReason string

const (
	// NormalizationShapeInvalid 表示记录本身不是可识别的对象形状。
	NormalizationShapeInvalid NormalizationReason = "shape-invalid"
	// NormalizationRequiredFieldInvalid 表示 Whistle 必需的字段缺失或非法。
	NormalizationRequiredFieldInvalid NormalizationReason = "required-field-invalid"
)

// NormalizationError 描述一条 Whistle 记录与规范化期望不符。
//
// 它只暴露固定字段路径与原因，不回显流量内容：调用方会把它变成对外的 metadata/错误上下文，
// 而原值可能含 token、URL 参数或错误栈。
type NormalizationError struct {
	// Path 是固定的 JSON 字段路径，例如 "$.id"、"$.startTime"、"$.req"。
	Path   string
	Reason NormalizationReason
}

func (e *NormalizationError) Error() string {
	return "whistle traffic capture is incompatible: " + e.Path + " (" + string(e.Reason) + ")"
}

// Normalize 把一条 Whistle 记录规范化成 w2x capture。
//
// 失败语义：只有 traffic ID、startTime 与 req 对象属于“整条记录不可用”，返回
// *NormalizationError 让调用方按单条失败处理；其余字段一律降级并留下 metadata issue 或
// completeness reason，不能因为一个可疑字段让整页读取失败。
func Normalize(src Source, limits Limits) (Capture, error) {
	if src.ID == "" || len(src.ID) > limits.Metadata.ShortStringBytes {
		return Capture{}, &NormalizationError{Path: "$.id", Reason: NormalizationRequiredFieldInvalid}
	}
	startMS, startedAt, ok := millisToISO(src.StartTime)
	if !ok {
		return Capture{}, &NormalizationError{Path: "$.startTime", Reason: NormalizationRequiredFieldInvalid}
	}
	if src.Request == nil {
		return Capture{}, &NormalizationError{Path: "$.req", Reason: NormalizationRequiredFieldInvalid}
	}

	n := &normalizer{limits: limits, reasons: newReasonSet()}
	observedEndTime := src.EndTime.Kind() != KindMissing && src.EndTime.Kind() != KindNull
	endedAt := n.optionalEndTime(src.EndTime, startMS)

	method := n.boundedMetadata(src.Request.Method, limits.Metadata.ShortStringBytes, IssueFieldMethod)
	var status *int
	if src.Response != nil {
		status = n.status(src.Response.StatusCode)
	}

	// captureError 是上游 TLS 失败 sentinel；Whistle 的隧道路径同时置 reqError，这里再兜一层，
	// 避免只有 sentinel 的记录被当成普通完整响应。中断是终局失败：任何一侧都不允许把 size=0
	// 升级成“可读的空正文”，所以这个事实也要传给正文判定。
	aborted := src.RequestError || src.ResponseError || src.CaptureError

	// Whistle 的 get-data 会把 body 转成 base64 后清空 body，随后 abort 可能再填入合成文本
	// `aborted`。只在“reqError:true 且 body 恰好是 aborted”这个明确组合下排除合成文本；
	// 共存的 base64 仍按原规则严格校验，缺失时继续按 framing 判定。
	syntheticRequestBody := src.RequestError && isStringValue(src.Request.Body.Text, "aborted")
	request := n.message(messageInput{
		headers:  src.Request.Headers,
		trailers: src.Request.Trailers,
		body:     src.Request.Body,
		aborted:  aborted,
	}, sideRequest, true, method, nil, syntheticRequestBody)

	var response *Message
	if src.Response != nil {
		message := n.message(messageInput{
			headers:  src.Response.Headers,
			trailers: src.Response.Trailers,
			body:     src.Response.Body,
			aborted:  aborted,
		}, sideResponse, observedEndTime, method, status, false)
		response = &message
	} else if observedEndTime {
		// 请求已经结束却没有 res 对象：正文和 headers 都没有来源，不能当成“无响应体”。
		n.reasons.add(ReasonHeadersMissing)
		n.reasons.add(ReasonBodyMissing)
	}

	url, domain := n.url(src.URL)
	clientIP := n.clientIP(src.Request.IP)
	protocol := n.boundedMetadata(src.Request.HTTPVersion, limits.Metadata.ShortStringBytes, IssueFieldHTTPVersion)
	errorMessage := n.errorMessage(src.ErrMsg)
	timing := n.timing(src, startMS, endedAt)
	matchedRules := n.matchedRules(src.Rules)

	completeness := n.reasons.freeze(true)
	if !observedEndTime && completeness.Complete {
		// 仍在进行且没有已知字段损失：complete 不能是 true，但没有具体 loss reason 可填。
		completeness = FreezeCompleteness(false, nil)
	}
	state := StateIncomplete
	switch {
	case aborted:
		state = StateAborted
	case endedAt == nil && !observedEndTime:
		state = StateInFlight
	case endedAt == nil:
		state = StateIncomplete
	case completeness.Complete:
		state = StateComplete
	}

	capture := Capture{
		TrafficID:      src.ID,
		URL:            url,
		Domain:         domain,
		ClientIP:       clientIP,
		Method:         method,
		Status:         status,
		Protocol:       protocol,
		StartedAt:      startedAt,
		EndedAt:        endedAt,
		Timing:         timing,
		Error:          errorMessage,
		State:          state,
		Tunnel:         src.IsHTTPS || methodEqual(method, "CONNECT"),
		Request:        request,
		Response:       response,
		MatchedRules:   matchedRules,
		Completeness:   completeness,
		MetadataIssues: sortedIssues(n.issues),
	}
	return capture, nil
}

// normalizer 收集一次规范化的 limits、reasons 与 metadata 归因。
//
// 它是有状态的中间对象，只活在一次 Normalize 调用内：这样各字段的降级路径共享同一份
// reason 集合，不必把集合沿调用链层层传递。
type normalizer struct {
	limits  Limits
	reasons *reasonSet
	issues  []MetadataIssue
}

func (n *normalizer) issue(field MetadataIssueField, reason MetadataIssueReason) {
	n.issueWith(field, reason, ReasonMetadataTruncated)
}

// issueWith 记录一条归因，并指定它带来的完整性 reason。
//
// 结束时间类问题属于“缺失”（metadata-missing），其余字段问题属于“被拒绝/截断”
// （metadata-truncated）：两者都表示字段不可信，但缺失与截断对 Agent 的意义不同。
func (n *normalizer) issueWith(field MetadataIssueField, reason MetadataIssueReason, completeness Reason) {
	recordIssue(n.reasons, &n.issues, field, reason, completeness)
}

type side int

const (
	sideRequest side = iota
	sideResponse
)

// messageInput 统一请求/响应两侧共用的规范化输入。
type messageInput struct {
	headers  HeaderSource
	trailers HeaderSource
	body     BodySource
	// aborted 表示这是一条中断记录（reqError/resError/captureError）。
	//
	// 中断记录的 size 可能恰为 0（契约 §8 的 req.size:0），但“中断前没有收到字节”不等于
	// “这一侧正文必定是 0 字节”，因此它不参与零长正文的判定。
	aborted bool
}

func (n *normalizer) message(
	raw messageInput,
	which side,
	required bool,
	requestMethod *string,
	responseStatus *int,
	syntheticBody bool,
) Message {
	headerReason := ReasonRequestHeadersTruncated
	bodyReason := ReasonRequestBodyTruncated
	if which == sideResponse {
		headerReason = ReasonResponseHeadersTruncated
		bodyReason = ReasonResponseBodyTruncated
	}
	headers := n.headers(raw.headers, headerReason, required)
	trailers := n.headers(raw.trailers, headerReason, false)

	bodyRequired := required
	if required {
		provablyAbsent := false
		if which == sideRequest {
			provablyAbsent = requestBodyProvablyAbsent(requestMethod, headers)
		} else {
			provablyAbsent = responseBodyProvablyAbsent(requestMethod, responseStatus)
		}
		bodyRequired = !provablyAbsent
	}
	// 长度信号是比 framing 更强的事实：Whistle 统计到字节数就说明确实有正文，即使 headers 里
	// 看不到 framing（例如被截断或对端实现不规范）。此时丢正文必须报 unavailable 而不是 absent。
	if raw.body.byteSignal() > 0 {
		bodyRequired = true
	}

	bodyRaw := raw.body
	if syntheticBody {
		bodyRaw = BodySource{Base64: raw.body.Base64}
	}
	body := n.body(bodyRaw, bodyReason, bodyRequired, !raw.aborted)

	contentType := n.contentType(headers, which)
	return Message{Headers: headers, Trailers: trailers, Body: body, ContentType: contentType}
}

// responseBodyProvablyAbsent 判断响应按 RFC 9110 可以没有正文。
func responseBodyProvablyAbsent(requestMethod *string, status *int) bool {
	if methodEqual(requestMethod, "HEAD") {
		return true
	}
	if methodEqual(requestMethod, "CONNECT") && status != nil && *status >= 200 && *status < 300 {
		return true
	}
	return status != nil && ((*status >= 100 && *status < 200) || *status == 204 || *status == 304)
}

// requestBodyProvablyAbsent 判断请求按 RFC 9112 §6 可以证明确实没有正文。
//
// body 信号只认 Transfer-Encoding 与非零 Content-Length；Content-Type 不是信号（Android
// 客户端给 GET 也统一带它）。headers 不完整或已截断时无法证明，必须保持 fail closed。
func requestBodyProvablyAbsent(method *string, headers HeaderBlock) bool {
	if !methodEqual(method, "GET") && !methodEqual(method, "HEAD") &&
		!methodEqual(method, "OPTIONS") && !methodEqual(method, "CONNECT") {
		return false
	}
	if headers.State != HeaderAvailable || headers.Truncated {
		return false
	}
	for _, entry := range headers.Entries {
		switch entry.Name {
		case "transfer-encoding":
			return false
		case "content-length":
			// 非零 Content-Length 声明了正文；零长度（含 "00"）不算信号。
			if strings.Trim(strings.TrimSpace(entry.Value), "0") != "" {
				return false
			}
		}
	}
	return true
}

// body 规范化一侧正文。
//
// required 表示“该侧必须能给出正文事实”：为 true 时缺失正文要记 body-missing 并降级为
// unavailable，而不是 absent。zeroLengthSafe 为 false 时禁止用 size=0 判定零长正文（中断记录）。
func (n *normalizer) body(raw BodySource, truncationReason Reason, required bool, zeroLengthSafe bool) Body {
	text, textIsString := raw.Text.Text()
	if textIsString && text != "" {
		return n.utf8Body(text, truncationReason)
	}
	if encoded, ok := raw.Base64.Text(); ok {
		if !isCanonicalBase64(encoded) {
			// 非法 base64 不能当空正文：字节内容不可信，replay 必须 fail closed。
			n.reasons.add(ReasonBodyMissing)
			return Body{State: BodyInvalidBase64}
		}
		return n.base64Body(encoded, truncationReason)
	}
	// 零长 body 只有在没有长度信号时才是真正的空正文；size>0 说明 Whistle 丢掉了正文，
	// 不能因为残留的空字符串就把它当成 empty。
	if textIsString && raw.Base64.Kind() == KindMissing && raw.byteSignal() == 0 {
		return emptyBody()
	}
	// bodyOmitted 表示 Whistle 没有给出正文内容形态（键缺失、`false` 或 `null`）。
	//
	// `null` 与 `false` 在“没有正文”这件事上等价（契约 §10）：`false` 是 `util.hasBody` 为假时
	// 保留的初始值，`null` 是 `formatBuffer(null)`——判定有正文但一个字节都没收到。两者都不是
	// 正文内容，所以 framing 证明该侧没有正文时必须同样停在 absent，不能被下面的零长判定改成
	// empty。键缺失（正文尚未产生）也在此列：framing 已证明没有正文，不需要字节佐证。
	bodyOmitted := raw.Text.Kind() == KindMissing || raw.Text.Kind() == KindNull
	if value, ok := raw.Text.Boolean(); ok && !value {
		bodyOmitted = true
	}
	base64Omitted := raw.Base64.Kind() == KindMissing
	if !required && bodyOmitted && base64Omitted {
		// framing 证明该侧没有正文（GET/HEAD 等）：这是比字节信号更强的结论，保持 absent。
		return Body{State: BodyAbsent}
	}
	// 零长正文：Whistle 对“确实没有捕获到字节”的一侧写 `body:false`、`body:null` 或 `body:""`
	// 且该侧 size 恰为 0（契约 §10 实测表）。这些取值也可能是“正文整段丢弃”，两者只能靠 size
	// 区分：丢弃时 size 是完整字节数（>0），所以只有 size 可靠地为 0 才能判成 empty。中断记录
	// （zeroLengthSafe=false）即使 size=0 也不升级：契约 §8 的中断形状就是 `req.size:0` +
	// `body:"aborted"`，中断是终局失败事实，不能用“收到 0 字节”断言这一侧正文为空。`body` 键
	// 缺失（KindMissing）表示正文尚未产生，同样不算 0 字节正文。
	if zeroLengthSafe && base64Omitted && raw.zeroLength() && zeroByteBodyForm(raw.Text) {
		return emptyBody()
	}
	if !base64Omitted || (!bodyOmitted && !textIsString) {
		n.reasons.add(ReasonBodyMissing)
		return Body{State: BodyUnavailable}
	}
	if required {
		n.reasons.add(ReasonBodyMissing)
		return Body{State: BodyUnavailable}
	}
	return Body{State: BodyAbsent}
}

func emptyBody() Body {
	total := 0
	return Body{
		State:       BodyEmpty,
		Payload:     &BodyPayload{Bytes: []byte{}, UTF8: true},
		StoredBytes: 0,
		TotalBytes:  &total,
	}
}

// utf8Body 规范化 Whistle 直接给出的文本正文（含合成文本与错误栈）。
func (n *normalizer) utf8Body(value string, truncationReason Reason) Body {
	raw := []byte(value)
	total := len(raw)
	if total <= n.limits.BodyBytesPerSide {
		return Body{
			State:       BodyAvailable,
			Payload:     &BodyPayload{Bytes: raw, UTF8: utf8.Valid(raw)},
			StoredBytes: total,
			TotalBytes:  &total,
		}
	}
	n.reasons.add(truncationReason)
	return truncatedBody(raw, n.limits.BodyBytesPerSide, total)
}

// base64Body 规范化 get-data 读出的 base64 正文。
func (n *normalizer) base64Body(encoded string, truncationReason Reason) Body {
	padding := 0
	switch {
	case strings.HasSuffix(encoded, "=="):
		padding = 2
	case strings.HasSuffix(encoded, "="):
		padding = 1
	}
	total := len(encoded)/4*3 - padding
	if total == 0 {
		return emptyBody()
	}
	if total <= n.limits.BodyBytesPerSide {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			n.reasons.add(ReasonBodyMissing)
			return Body{State: BodyInvalidBase64}
		}
		return Body{
			State:       BodyAvailable,
			Payload:     &BodyPayload{Bytes: decoded, UTF8: utf8.Valid(decoded)},
			StoredBytes: len(decoded),
			TotalBytes:  &total,
		}
	}
	n.reasons.add(truncationReason)
	// 只解出够切的那段前缀，避免为了截断先把整个超限正文解进内存。
	prefixChars := 4 * ((n.limits.BodyBytesPerSide + 2) / 3)
	if prefixChars > len(encoded) {
		prefixChars = len(encoded)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded[:prefixChars])
	if err != nil {
		n.reasons.add(ReasonBodyMissing)
		return Body{State: BodyInvalidBase64}
	}
	return truncatedBody(decoded, n.limits.BodyBytesPerSide, total)
}

// truncatedBody 按字节切到上限，再最多回退 3 字节找回合法 UTF-8 边界。
//
// 切点最多毁掉一个字符（UTF-8 单字符最长 4 字节），所以回退 3 字节足够。回退不能把
// storedBytes 削到 0：truncated 的存储不变量要求它非零。回退只发生在写入侧，读入侧照
// storedBytes 原样接受，保证 consumer 看到的前缀是同一份字节。
func truncatedBody(source []byte, maximumBytes int, totalBytes int) Body {
	cut := min(maximumBytes, len(source))
	for back := 0; back <= 3; back++ {
		kept := cut - back
		if kept <= 0 {
			break
		}
		candidate := source[:kept]
		if utf8.Valid(candidate) {
			return truncatedCapture(candidate, totalBytes, true)
		}
	}
	return truncatedCapture(source[:cut], totalBytes, false)
}

func truncatedCapture(prefix []byte, totalBytes int, validUTF8 bool) Body {
	// 复制一份而不是留切片视图：视图会把整个原始解码缓冲一直钉在内存里。
	bytes := make([]byte, len(prefix))
	copy(bytes, prefix)
	return Body{
		State:       BodyTruncated,
		Payload:     &BodyPayload{Bytes: bytes, UTF8: validUTF8},
		StoredBytes: len(bytes),
		TotalBytes:  &totalBytes,
	}
}

// headers 规范化一侧 headers/trailers。
func (n *normalizer) headers(raw HeaderSource, truncationReason Reason, required bool) HeaderBlock {
	if !raw.Present {
		if required {
			n.reasons.add(ReasonHeadersMissing)
		}
		return HeaderBlock{State: HeaderUnavailable, Entries: []HeaderEntry{}, Truncated: false}
	}
	entries := make([]HeaderEntry, 0, min(len(raw.Fields), n.limits.Headers.EntriesPerSide))
	blockBytes := 0
	truncated := false

outer:
	for _, field := range raw.Fields {
		if len(entries)+1 > n.limits.Headers.EntriesPerSide {
			truncated = true
			break
		}
		if field.Invalid || !headerNameValid(field.Name) {
			truncated = true
			break
		}
		name := strings.ToLower(field.Name)
		original := rawOriginalName(raw.RawNames, name, field.Name)
		nameBytes := len(name)
		if len(original) > nameBytes {
			nameBytes = len(original)
		}
		if nameBytes > n.limits.Headers.NameBytes {
			truncated = true
			break
		}
		for _, value := range field.Values {
			if len(entries)+1 > n.limits.Headers.EntriesPerSide {
				truncated = true
				break outer
			}
			valueBytes := len(value)
			entryBytes := nameBytes + 4 + valueBytes
			if valueBytes > n.limits.Headers.ValueBytes ||
				blockBytes+entryBytes > n.limits.Headers.BlockBytesPerSide {
				truncated = true
				break outer
			}
			entries = append(entries, HeaderEntry{Name: name, OriginalName: original, Value: value})
			blockBytes += entryBytes
		}
	}
	if truncated {
		n.reasons.add(truncationReason)
	}
	return HeaderBlock{State: HeaderAvailable, Entries: entries, Truncated: truncated}
}

// rawOriginalName 按 Whistle 的 rawHeaderNames 还原观察拼写，缺失时回退到原样名字。
func rawOriginalName(rawNames map[string]string, lower, observed string) string {
	if candidate, ok := rawNames[lower]; ok && candidate != "" {
		return candidate
	}
	if candidate, ok := rawNames[observed]; ok && candidate != "" {
		return candidate
	}
	return observed
}

// contentType 从已规范化 header 中取 content-type 作为该侧媒体类型。
func (n *normalizer) contentType(headers HeaderBlock, which side) *string {
	for _, entry := range headers.Entries {
		if entry.Name != "content-type" {
			continue
		}
		field := IssueFieldRequestType
		if which == sideResponse {
			field = IssueFieldResponseType
		}
		return n.boundedMetadata(Str(entry.Value), n.limits.Metadata.ShortStringBytes, field)
	}
	return nil
}

// boundedMetadata 规范化共享短字符串上限的元数据字段。
func (n *normalizer) boundedMetadata(value Value, maximumBytes int, field MetadataIssueField) *string {
	switch value.Kind() {
	case KindMissing, KindNull:
		return nil
	case KindString:
		text, _ := value.Text()
		if len(text) > maximumBytes {
			n.issue(field, IssueSizeLimit)
			return nil
		}
		return &text
	default:
		n.issue(field, IssueInvalidType)
		return nil
	}
}

func (n *normalizer) url(value Value) (*string, *string) {
	text, ok := value.Text()
	if !ok {
		n.issue(IssueFieldURL, IssueInvalidType)
		return nil, nil
	}
	if len(text) > n.limits.Metadata.URLBytes {
		n.issue(IssueFieldURL, IssueSizeLimit)
		return nil, nil
	}
	domain, ok := parseDomain(text)
	if !ok {
		// URL 原文仍然可用（只是域名不可证明），因此保留 url、置空 domain 并记归因。
		n.issueWith(IssueFieldURL, IssueInvalidValue, ReasonMetadataMissing)
		return &text, nil
	}
	if domain == "" {
		// 可解析但没有主机（例如 CONNECT 隧道的 "host:port" 或非分层 scheme）。
		return &text, nil
	}
	return &text, &domain
}

func (n *normalizer) clientIP(value Value) *string {
	if value.Kind() == KindMissing {
		return nil
	}
	text, ok := value.Text()
	if !ok {
		n.issue(IssueFieldClientIP, IssueInvalidType)
		return nil
	}
	if len(text) > n.limits.Metadata.ShortStringBytes {
		n.issue(IssueFieldClientIP, IssueSizeLimit)
		return nil
	}
	canonical, ok := canonicalIP(text)
	if !ok {
		n.issue(IssueFieldClientIP, IssueInvalidValue)
		return nil
	}
	return &canonical
}

func (n *normalizer) status(value Value) *int {
	switch value.Kind() {
	case KindMissing:
		return nil
	case KindString:
		text, _ := value.Text()
		// captureError 是上游 TLS 失败的 sentinel（state 已表达失败），不是截断的 metadata。
		if text == "captureError" {
			return nil
		}
		if len(text) == 3 && text[0] >= '1' && text[0] <= '9' && isDigits(text[1:]) {
			code := int(text[0]-'0')*100 + int(text[1]-'0')*10 + int(text[2]-'0')
			return &code
		}
		n.issue(IssueFieldStatusCode, IssueInvalidValue)
		return nil
	case KindNumber:
		number, _ := value.Number()
		if math.Trunc(number) == number && number >= 0 && number <= 999 {
			code := int(number)
			return &code
		}
		n.issue(IssueFieldStatusCode, IssueInvalidValue)
		return nil
	default:
		n.issue(IssueFieldStatusCode, IssueInvalidType)
		return nil
	}
}

func (n *normalizer) errorMessage(value Value) *string {
	if value.Kind() == KindMissing {
		return nil
	}
	text, ok := value.Text()
	if !ok {
		n.issue(IssueFieldErrorMessage, IssueInvalidType)
		return nil
	}
	if len(text) > n.limits.Metadata.ErrorBytes {
		n.issue(IssueFieldErrorMessage, IssueSizeLimit)
		return nil
	}
	return &text
}

// optionalEndTime 规范化可选结束时间。
//
// 非法取值只让 endedAt 变 null 并记 metadata issue，不伪造结束时间；结束时间缺失/为 null
// 表示请求仍在进行，不算问题。
func (n *normalizer) optionalEndTime(value Value, startMS int64) *string {
	switch value.Kind() {
	case KindMissing, KindNull:
		return nil
	case KindNumber:
		number, _ := value.Number()
		if math.IsNaN(number) || math.IsInf(number, 0) {
			n.issueWith(IssueFieldEndTime, IssueInvalidValue, ReasonMetadataMissing)
			return nil
		}
		if number < float64(startMS) {
			n.issueWith(IssueFieldEndTime, IssueNonMonotonic, ReasonMetadataMissing)
			return nil
		}
		if _, iso, ok := millisToISO(value); ok {
			return &iso
		}
		n.issueWith(IssueFieldEndTime, IssueInvalidValue, ReasonMetadataMissing)
		return nil
	default:
		n.issueWith(IssueFieldEndTime, IssueInvalidType, ReasonMetadataMissing)
		return nil
	}
}

// timing 按 Whistle 固定的 phase 顺序计算阶段耗时。
//
// ttfb 是 Whistle 直接给的耗时值，其余 phase 是相邻绝对时间戳的差值；非单调时间戳只被丢弃
// 并记归因，不回退成 0 或负数。
func (n *normalizer) timing(src Source, startMS int64, endedAt *string) []TimingEntry {
	entries := make([]TimingEntry, 0, 6)
	if src.TTFB.Kind() != KindMissing {
		number, ok := src.TTFB.Number()
		if ok && !math.IsNaN(number) && !math.IsInf(number, 0) && number >= 0 {
			entries = append(entries, TimingEntry{Name: "ttfb", DurationMs: number})
		} else if ok {
			n.issue(IssueFieldTTFB, IssueInvalidValue)
		} else {
			n.issue(IssueFieldTTFB, IssueInvalidType)
		}
	}

	phases := [...]struct {
		name  string
		value Value
		field MetadataIssueField
	}{
		{name: "dns", value: src.DNSTime, field: IssueFieldDNSTime},
		{name: "https", value: src.HTTPSTime, field: IssueFieldHTTPSTime},
		{name: "request", value: src.RequestTime, field: IssueFieldRequestTime},
		{name: "response", value: src.ResponseTime, field: IssueFieldResponseTime},
		{name: "download", value: src.EndTime, field: IssueFieldEndTime},
	}
	previous := float64(startMS)
	for _, phase := range phases {
		if phase.value.Kind() == KindMissing {
			continue
		}
		number, ok := phase.value.Number()
		if !ok {
			n.issue(phase.field, IssueInvalidType)
			continue
		}
		if math.IsNaN(number) || math.IsInf(number, 0) {
			n.issue(phase.field, IssueInvalidValue)
			continue
		}
		if number < previous {
			n.issue(phase.field, IssueNonMonotonic)
			continue
		}
		if len(entries)+1 > n.limits.Metadata.TimingEntries {
			n.issue(IssueFieldTiming, IssueEntryLimit)
			break
		}
		entries = append(entries, TimingEntry{Name: phase.name, DurationMs: number - previous})
		previous = number
	}
	// 结束时间存在但不可用（null 或非法）时，缺少的是“流量结束时刻”这个元数据。
	if endedAt == nil && src.EndTime.Kind() != KindMissing {
		n.reasons.add(ReasonMetadataMissing)
	}
	return entries
}

// matchedRules 按 Whistle 观察顺序扁平化命中规则。
//
// 只处理扁平化后的前 N 项，并让因字段/单项问题被丢弃的条目继续占用观察位置：否则异常数据
// 可以让实现跳过坏项继续吃后面的项，放大单条 capture 的内存占用。
func (n *normalizer) matchedRules(raw RulesSource) []MatchedRule {
	if !raw.Present {
		n.reasons.add(ReasonRulesMissing)
		return nil
	}
	result := make([]MatchedRule, 0, min(len(raw.Groups), n.limits.Rules.Items))
	observed := 0
	totalBytes := 2
	for _, group := range raw.Groups {
		if n.rulesLimitReached(observed + 1) {
			return result
		}
		candidates := group.List
		if len(candidates) == 0 {
			candidates = []RuleEntry{group.Top}
		}
		for _, candidate := range candidates {
			if n.rulesLimitReached(observed + 1) {
				return result
			}
			observed++
			rule, ok := n.matchedRule(group.Operator, candidate)
			if !ok {
				continue
			}
			itemBytes, err := CanonicalJSONBytes(rule)
			if err != nil {
				// 规则条目只含字符串，序列化失败属于内部错误；按截断处理，不输出不可计量的项。
				n.reasons.add(ReasonRulesTruncated)
				continue
			}
			nextTotal := totalBytes + itemBytes
			if len(result) > 0 {
				nextTotal++
			}
			if nextTotal > n.limits.Rules.TotalBytes {
				n.reasons.add(ReasonRulesTruncated)
				return result
			}
			result = append(result, rule)
			totalBytes = nextTotal
		}
	}
	return result
}

func (n *normalizer) rulesLimitReached(observed int) bool {
	if observed <= n.limits.Rules.Items {
		return false
	}
	n.reasons.add(ReasonRulesTruncated)
	return true
}

func (n *normalizer) matchedRule(operator string, entry RuleEntry) (MatchedRule, bool) {
	if entry.Invalid || operator == "" || len(operator) > n.limits.Rules.OperatorBytes {
		n.reasons.add(ReasonRulesTruncated)
		return MatchedRule{}, false
	}
	rule := MatchedRule{
		Operator: operator,
		Scope:    ruleScope(entry.File),
		Pattern:  n.ruleField(entry.RawPattern, n.limits.Rules.PatternBytes),
		Raw:      n.ruleField(entry.Raw, n.limits.Rules.RawBytes),
	}
	size, err := CanonicalJSONBytes(rule)
	if err != nil || size > n.limits.Rules.ItemBytes {
		n.reasons.add(ReasonRulesTruncated)
		return MatchedRule{}, false
	}
	return rule, true
}

// ruleField 返回有界的规则字段；类型不符或超限时置 null 并标记截断。
//
// 不返回字段前缀：半条 DSL 会让 Agent 误以为看到的是完整 pattern。
func (n *normalizer) ruleField(value Value, maximumBytes int) *string {
	text, ok := value.Text()
	if !ok || len(text) > maximumBytes {
		n.reasons.add(ReasonRulesTruncated)
		return nil
	}
	return &text
}

// ruleScope 按 Whistle 的 list 标识精确映射作用域。
//
// 只认 w2x 自己的 managed list；Default、插件和其他 named list 一律 unknown，不根据正文猜。
func ruleScope(file Value) RuleScope {
	text, ok := file.Text()
	if !ok {
		return ScopeUnknown
	}
	switch text {
	case "File: " + control.ManagedSessionListName:
		return ScopeSession
	case "File: " + control.ManagedRecordActiveListName:
		return ScopeRecord
	default:
		return ScopeUnknown
	}
}

// CanonicalJSONBytes 返回 v 的 canonical JSON 字节数（与协议写路径一致，不转义 HTML）。
//
// 规则条目与单 item 预算都用它计量，保证“判断是否超限”和“真正写出的字节”是同一份序列化
// 结果，不会因为两处转义策略不同而出现超帽输出。
func CanonicalJSONBytes(v any) (int, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return 0, err
	}
	// Encode 总会追加一个换行，它不属于 canonical JSON 内容。
	return buffer.Len() - 1, nil
}

// base64AlphabetByte 判断字节是否属于标准 base64 字母表（不含补位）。
func base64AlphabetByte(c byte) bool {
	switch {
	case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	}
	return c == '+' || c == '/'
}

// canonicalBase64Shape 判断 base64 的形状是否规范：长度是 4 的倍数；除末尾补位外只含
// A-Z a-z 0-9 + /；末尾补位只允许 `xx==` 或 `xxx=`；空串合法。
//
// 逐字节线性扫描，不用正则：单条 1 MiB 正文的 base64 约 1.4 MB，Go regexp 对这个模式走 NFA
// 逐字符模拟，比直接比较字节慢一个量级以上，实测是 w2x 进程里最大的 CPU 热点（宿主 `sample` 落在
// `regexp.(*machine).add/step`、`MatchRunePos`），即使只做子串过滤也一样慢。这里是纯 O(n)
// 判断，语义与原正则逐条对齐（含“补位只能出现在末尾”）。
func canonicalBase64Shape(value string) bool {
	if len(value)%4 != 0 {
		return false
	}
	// 尾部补位的个数只能是 0..2：`===`、`====` 一类都会被后面的字母表检查拒绝，
	// 因为剩下的“正文”里还残留 `=`。
	padding := 0
	if len(value) >= 1 && value[len(value)-1] == '=' {
		padding = 1
		if len(value) >= 2 && value[len(value)-2] == '=' {
			padding = 2
		}
	}
	// 长度已是 4 的倍数，所以去掉 1 个补位后正文长度必为 4k+3、去掉 2 个必为 4k+2，
	// 正好对应 `xxx=` 与 `xx==` 两种形态，不需要再单独校验“补位组”的长度。
	for i := 0; i < len(value)-padding; i++ {
		if !base64AlphabetByte(value[i]) {
			return false
		}
	}
	return true
}

// isCanonicalBase64 判断 Whistle 给出的 base64 是否是唯一可逆的规范编码。
//
// 仅形状合法还不够：尾部补位组必须能原样编码回去，否则同一份字节有多种写法，无法判断
// 正文是否被改写。
func isCanonicalBase64(value string) bool {
	if !canonicalBase64Shape(value) {
		return false
	}
	if !strings.HasSuffix(value, "=") {
		return true
	}
	finalQuantum := value[len(value)-4:]
	decoded, err := base64.StdEncoding.DecodeString(finalQuantum)
	if err != nil {
		return false
	}
	return base64.StdEncoding.EncodeToString(decoded) == finalQuantum
}

// headerNameValid 判断 header 名是否是 RFC 9110 token。
func headerNameValid(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !headerNameByte(name[i]) {
			return false
		}
	}
	return true
}

func headerNameByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// jsMaxDateMillis 是 JS Date 能表示的最大毫秒偏移（±8.64e15）。
const jsMaxDateMillis = 8.64e15

// millisToISO 把有限毫秒数转成 canonical UTC ISO 字符串。
//
// 超出 JS Date 可表示范围或年份不在 4 位范围内时视为不可用：JS 会用扩展年份写法
// （"+010000-…"），w2x 的时间字段必须是可被通用时间解析的 ISO 8601，不能悄悄换成另一种形状。
func millisToISO(value Value) (int64, string, bool) {
	number, ok := value.Number()
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, "", false
	}
	if number < -jsMaxDateMillis || number > jsMaxDateMillis {
		return 0, "", false
	}
	// JS Date 的 TimeClip 向零截断小数毫秒；时间字段本身必须是整数毫秒。
	millis := int64(number)
	moment := time.UnixMilli(millis).UTC()
	if moment.Year() < 0 || moment.Year() > 9999 {
		return 0, "", false
	}
	return millis, moment.Format("2006-01-02T15:04:05.000Z"), true
}

func isDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func isStringValue(value Value, want string) bool {
	text, ok := value.Text()
	return ok && text == want
}

// zeroByteBodyForm 判断 Whistle 的 `body` 取值是否是“没有收到字节”的形态。
//
// 依据契约 §10 的宿主机实测（Whistle 2.10.9）：零长正文的 `body` 可能是 `false`（`util.hasBody`
// 为假时保留的初始值）、`null`（`lib/inspectors/data.js` 的 `reqData.body = util.formatBuffer(body)`
// 对空 Buffer 得到 null）或 `""`。三者都表示这一侧没有捕获到字节，含义相同。
//
// `body` 键缺失（KindMissing）不在其中：它表示正文尚未产生。`Boolean()`/`Text()` 的 ok 才能区分
// “键缺失”与“值是 false/空串”，不能用零值代替观测事实。
func zeroByteBodyForm(value Value) bool {
	switch value.Kind() {
	case KindNull:
		return true
	case KindString:
		text, _ := value.Text()
		return text == ""
	case KindBool:
		flag, _ := value.Boolean()
		return !flag
	default:
		return false
	}
}

func methodEqual(method *string, want string) bool {
	return method != nil && strings.EqualFold(*method, want)
}
