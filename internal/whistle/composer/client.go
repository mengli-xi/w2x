package composer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"w2x/internal/traffic/capture"
)

// 适配器默认值。
//
// 时限覆盖 POST、读完响应体与清理；wire/decoded 两个字节上限用于在 JSON 解析之前拦住
// 失控回包。正文的 3 MiB 上限由 capture.Limits 单独承担（那是投影事实，不是传输保护）。
const (
	// DefaultRequestTimeout 是单次 composer 请求的总时限。
	DefaultRequestTimeout = 30 * time.Second
	// DefaultMaxWireBytes 是回包 wire 字节上限。
	DefaultMaxWireBytes int64 = 64 << 20
	// DefaultMaxDecodedBytes 是回包解码后字节上限。
	DefaultMaxDecodedBytes int64 = 64 << 20
	// EarlyResponseBytes 是 Whistle 提前回包阈值（lib/service/composer.js MAX_LENGTH）。
	//
	// 正文第一次超过 2 MiB 时 composer 立刻回包并继续读剩余响应，没有完成/总长标记；因此超过该
	// 阈值的 base64 只能证明前缀，totalBytes 必须为 null。
	EarlyResponseBytes = 2 * 1024 * 1024
)

// controlURLPattern 只接受 loopback IPv4 控制地址，避免把重放请求发给远端主机。
var controlURLPattern = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})$`)

// BodyState 是请求体的重建方式。
type BodyState string

const (
	// BodyAbsent 表示原请求可证明没有正文：payload 字段整体省略。
	BodyAbsent BodyState = "absent"
	// BodyBytes 表示按原字节发送；零长度字节表示显式的空正文。
	BodyBytes BodyState = "bytes"
)

// Body 是重建后的请求体。
//
// Bytes 只在 State 为 BodyBytes 时有意义；零长度切片与 nil 都表示“确有正文且长度为 0”，
// 与 BodyAbsent 的“省略正文”是两种不同事实。
type Body struct {
	State BodyState
	Bytes []byte
}

// Request 是一次 Composer 重放请求。
//
// Headers 是 `name: value` 行拼成的字符串：只有字符串形式的 headers 才能进入 Whistle 的
// composer 历史判断（`checkHistory` 要求 url/method/headers 都是字符串），noStore 也必须依赖
// 这个前提才有效。
type Request struct {
	Method  string
	URL     string
	Headers string
	Body    Body
	Wait    bool
}

// Mode 是一次重放的结果模式。
type Mode string

const (
	// ModeWait 表示等到了回包（含 Whistle 代理错误页与提前回包）。
	ModeWait Mode = "wait"
	// ModeNoWait 表示只取得 dispatch ack，请求是否成功未知。
	ModeNoWait Mode = "no-wait"
)

// Result 是解析后的重放结果。
//
// Response 复用 capture 的响应消息形状：headers/trailers 已按条目与字节上限裁剪，正文已按
// capture.Limits 裁剪并标记 truncated；调用方只需把它投影成公开字段，不需要重新解释 Whistle
// 回包。
type Result struct {
	Mode       Mode
	StatusCode int
	Response   capture.Message
}

// Options 是 Client 的构造参数。
//
// ControlURL 必须精确形如 http://127.0.0.1:<port>。HTTPClient 是 transport 注入点：为 nil 时
// 使用不读取代理环境变量的默认 transport；注入时复制该 client 并禁止跟随重定向。时限/上限传 0
// 表示使用默认值，负数视为配置错误。Capture 的零值整体退回 capture.DefaultLimits()。
type Options struct {
	ControlURL      string
	HTTPClient      *http.Client
	RequestTimeout  time.Duration
	MaxWireBytes    int64
	MaxDecodedBytes int64
	Capture         capture.Limits
}

// Client 是 composer 重放客户端。可并发使用；每次 Replay 独立计时。
type Client struct {
	endpoint   string
	httpClient *http.Client
	timeout    time.Duration
	maxWire    int64
	maxDecoded int64
	capture    capture.Limits
}

// New 构造客户端。
//
// 控制地址、时限或上限非法时返回 configuration-invalid，不发出任何请求。
func New(options Options) (*Client, error) {
	control, err := parseControlURL(options.ControlURL)
	if err != nil {
		return nil, err
	}
	timeout, err := positiveDuration(options.RequestTimeout, DefaultRequestTimeout, "$.requestTimeout")
	if err != nil {
		return nil, err
	}
	maxWire, err := positiveBytes(options.MaxWireBytes, DefaultMaxWireBytes, "$.maxWireBytes")
	if err != nil {
		return nil, err
	}
	maxDecoded, err := positiveBytes(options.MaxDecodedBytes, DefaultMaxDecodedBytes, "$.maxDecodedBytes")
	if err != nil {
		return nil, err
	}
	limits := options.Capture
	if limits.Metadata.ShortStringBytes <= 0 {
		limits = capture.DefaultLimits()
	}
	return &Client{
		endpoint:   control + "/cgi-bin/composer",
		httpClient: buildHTTPClient(options.HTTPClient),
		timeout:    timeout,
		maxWire:    maxWire,
		maxDecoded: maxDecoded,
		capture:    limits,
	}, nil
}

// Replay 发出一次重放请求并按 wait 模式严格解析回包。
//
// 总时限覆盖 POST、读完响应体与清理。调用方必须在 POST 之前决定是否允许取消：本方法返回错误时
// 无法区分“请求未发出”和“请求已发出但结果不可证明”，因此除 configuration-invalid/request-invalid
// （设计上不会发生在 POST 前校验之后）外，调用方必须按 effect-unknown 处理。
func (c *Client) Replay(ctx context.Context, request Request) (Result, error) {
	if ctx == nil {
		return Result{}, NewError(ReasonRequestInvalid, "$.context")
	}
	if err := validateRequest(request); err != nil {
		return Result{}, err
	}
	payload, err := encodePayload(request)
	if err != nil {
		return Result{}, newErrorWithCause(err, ReasonRequestInvalid, "$.payload")
	}

	requestCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpRequest, err := http.NewRequestWithContext(requestCtx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return Result{}, newErrorWithCause(err, ReasonRequestInvalid, "$")
	}
	httpRequest.Header.Set("content-type", "application/json")
	httpRequest.Header.Set("accept", "application/json")

	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return Result{}, abortError(requestCtx, err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// 有界丢弃错误响应体，避免连接无法复用；响应内容不进入错误输出。
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return Result{}, &Error{reason: ReasonHTTPError, path: "$", httpStatus: response.StatusCode}
	}
	encoded := response.Header.Get("Content-Encoding") != ""
	body, readErr := readBoundedBody(requestCtx, response.Body, response.ContentLength, encoded,
		c.maxWire, c.maxDecoded)
	if readErr != nil {
		return Result{}, readErr
	}
	return parseEnvelope(body, request.Wait, c.capture)
}

// composerPayload 是 /cgi-bin/composer 的 JSON body。
//
// noStore 只在 url/method/headers 都是字符串时才可能被 checkHistory 接受，因此 headers 永远
// 输出（即使是空串）；enableProxyRules 让 Session 与 active Record 规则照常作用到重放请求。
// body/base64 用指针区分“省略”和“显式空串”。
type composerPayload struct {
	URL              string  `json:"url"`
	Method           string  `json:"method"`
	Headers          string  `json:"headers"`
	NeedResponse     bool    `json:"needResponse,omitempty"`
	Body             *string `json:"body,omitempty"`
	Base64           *string `json:"base64,omitempty"`
	NoStore          bool    `json:"noStore"`
	EnableProxyRules bool    `json:"enableProxyRules"`
	UseH2            bool    `json:"useH2"`
}

// encodePayload 构造 Composer JSON 请求体。
//
// 二进制正文只能通过 canonical base64 无损传递；零长度正文发送空的 body/base64 而不是省略，
// 这样“确有正文且长度为 0”不会被 Whistle 当成“没有正文”。
func encodePayload(request Request) ([]byte, error) {
	payload := composerPayload{
		URL:              request.URL,
		Method:           request.Method,
		Headers:          request.Headers,
		NeedResponse:     request.Wait,
		NoStore:          true,
		EnableProxyRules: true,
		UseH2:            false,
	}
	if request.Body.State == BodyBytes {
		empty := ""
		encoded := base64.StdEncoding.EncodeToString(request.Body.Bytes)
		payload.Body = &empty
		payload.Base64 = &encoded
	}
	return json.Marshal(payload)
}

// validateRequest 校验 POST 之前的本地参数；失败时不发出请求。
func validateRequest(request Request) error {
	if request.Method == "" || request.URL == "" {
		return NewError(ReasonRequestInvalid, "$")
	}
	switch request.Body.State {
	case BodyAbsent, BodyBytes:
	default:
		return NewError(ReasonRequestInvalid, "$.body")
	}
	return nil
}

// readBoundedBody 逐块读取回包并施加 wire/decoded 两级字节上限。
//
// encoded 为 true 时 wire 上限只由 Content-Length 校验（线上压缩字节数无法从解码后长度反推），
// 但仍限制 decoded 字节；否则读取字节同时计入两者。超限是 adapter-limit-exceeded，不能把被截断
// 的 JSON 当回包解析。
func readBoundedBody(
	ctx context.Context,
	body io.Reader,
	contentLength int64,
	encoded bool,
	maxWire int64,
	maxDecoded int64,
) ([]byte, *Error) {
	if contentLength > maxWire {
		return nil, NewError(ReasonAdapterLimitExceeded, "$")
	}
	buffer := make([]byte, 32*1024)
	var out bytes.Buffer
	var decoded int64
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			decoded += int64(n)
			if decoded > maxDecoded || (!encoded && decoded > maxWire) {
				return nil, NewError(ReasonAdapterLimitExceeded, "$")
			}
			out.Write(buffer[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out.Bytes(), nil
			}
			return nil, abortError(ctx, err)
		}
	}
}

// abortError 把 transport 层错误映射成稳定原因。
//
// context.Cause 是唯一可靠来源：transport 返回的错误可能被包装多次；调用方取消与本地总时限在
// 这里分开，但两者都发生在 POST 之后，调用方仍必须按 effect-unknown 处理。
func abortError(ctx context.Context, cause error) *Error {
	causeErr := context.Cause(ctx)
	switch {
	case errors.Is(causeErr, context.DeadlineExceeded):
		return newErrorWithCause(causeErr, ReasonRequestTimeout, "$")
	case errors.Is(causeErr, context.Canceled):
		return newErrorWithCause(causeErr, ReasonCancelled, "$")
	default:
		return newErrorWithCause(cause, ReasonRequestFailed, "$")
	}
}

// parseControlURL 严格解析 loopback 控制地址。
func parseControlURL(value string) (string, error) {
	match := controlURLPattern.FindStringSubmatch(value)
	if match == nil {
		return "", NewError(ReasonConfigurationInvalid, "$.controlUrl")
	}
	port, err := strconv.Atoi(match[1])
	if err != nil || port < 1 || port > 65535 {
		return "", NewError(ReasonConfigurationInvalid, "$.controlUrl")
	}
	return value, nil
}

// positiveDuration 把 0 解释为默认值，负值视为配置错误。
func positiveDuration(value, fallback time.Duration, path string) (time.Duration, error) {
	if value == 0 {
		return fallback, nil
	}
	if value < 0 {
		return 0, NewError(ReasonConfigurationInvalid, path)
	}
	return value, nil
}

// positiveBytes 把 0 解释为默认值，负值视为配置错误。
func positiveBytes(value, fallback int64, path string) (int64, error) {
	if value == 0 {
		return fallback, nil
	}
	if value < 0 {
		return 0, NewError(ReasonConfigurationInvalid, path)
	}
	return value, nil
}

// buildHTTPClient 准备隔离的 HTTP 客户端。
//
// 默认 transport 关闭环境代理，保证控制请求不会因 HTTP_PROXY 被转发到外部；注入的 client 复制后
// 禁止重定向，避免 loopback 控制地址被 3xx 引到别处。
func buildHTTPClient(injected *http.Client) *http.Client {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if injected != nil {
		cloned := *injected
		cloned.CheckRedirect = noRedirect
		return &cloned
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{CheckRedirect: noRedirect}
	}
	clonedTransport := transport.Clone()
	clonedTransport.Proxy = nil
	return &http.Client{Transport: clonedTransport, CheckRedirect: noRedirect}
}
