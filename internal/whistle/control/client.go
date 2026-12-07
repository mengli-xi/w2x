// Package control 是 Whistle 2.10.9 本地 control API 的 typed 客户端。
//
// 它只接受 http://127.0.0.1:<port>，每请求最多 2 秒、响应体有界，只解析握手与 managed Rules list
// 需要的 endpoint；不向调用方暴露 raw request，也不把 HTTP 可达当成 instance identity 证明。写入方法
// 只返回 Whistle 的 acknowledgement 与一次 read-back 快照，最终效果必须由调用方逐项比对判定。
package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultRequestTimeout 是单次 control API 请求的上限。
	DefaultRequestTimeout = 2 * time.Second
	// MaxResponseBytes 是普通 control 请求的响应体上限；get-data 只带 count=1，超过即视为协议不兼容。
	//
	// managed list 读回单独使用 MaxListResponseBytes，见 managed_lists.go。
	MaxResponseBytes = 1024 * 1024
)

// FailureKind 是 control 失败的封闭分类。
type FailureKind string

const (
	// FailureUnreachable 表示连接失败/重置，没有可验证的 HTTP 响应。
	FailureUnreachable FailureKind = "unreachable"
	// FailureTimeout 表示请求超过 per-request 或 caller deadline。
	FailureTimeout FailureKind = "timeout"
	// FailureCancelled 表示调用方主动取消。
	FailureCancelled FailureKind = "cancelled"
	// FailureHTTP 表示收到了非 2xx 响应。
	FailureHTTP FailureKind = "http-error"
	// FailureIncompatible 表示响应不是合法 JSON 或不符合最小字段契约。
	FailureIncompatible FailureKind = "incompatible"
	// FailureLimit 表示请求在发送前就被本地限额拒绝，Whistle 侧没有任何 effect。
	FailureLimit FailureKind = "limit"
	// FailureInvalid 表示调用前提不满足（例如要操作的 list 不存在），同样没有 Whistle effect。
	FailureInvalid FailureKind = "invalid-request"
)

// Failure 是 typed control 失败；Reason 是稳定的机器可读原因。
type Failure struct {
	// Kind 是失败分类。
	Kind FailureKind
	// Reason 是稳定原因码，例如 RESPONSE_JSON_INVALID。
	Reason string
	// StatusCode 只在 Kind 为 FailureHTTP 时有效。
	StatusCode int
	// Limit/Maximum/Actual 只在 Kind 为 FailureLimit 时有效：超限项、上限与实测字节数。
	//
	// 它们让上层能生成 details，而不必重新计算结果。
	Limit   string
	Maximum int
	Actual  int
}

func (f *Failure) Error() string {
	if f.Kind == FailureLimit {
		return fmt.Sprintf("control: %s (%s, %s %d > %d)", f.Kind, f.Reason, f.Limit, f.Actual, f.Maximum)
	}
	if f.StatusCode != 0 {
		return fmt.Sprintf("control: %s (%s, status %d)", f.Kind, f.Reason, f.StatusCode)
	}
	return fmt.Sprintf("control: %s (%s)", f.Kind, f.Reason)
}

// Client 是固定 127.0.0.1:<port> 的 Whistle control API 客户端。
//
// 零值不可用；必须通过 New 构造，避免出现无法解释的 base URL 或代理设置。
type Client struct {
	baseURL        string
	http           *http.Client
	requestTimeout time.Duration
}

// New 构造只访问 http://127.0.0.1:<port> 的客户端。
//
// 端口必须合法；不使用环境代理（Transport 未设置 Proxy，默认会读 HTTP_PROXY，因此显式禁用），
// 避免托管实例的本地 control 请求被代理到外部。
func New(port int) (*Client, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("control: port must be 1..65535")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		baseURL: "http://127.0.0.1:" + strconv.Itoa(port),
		http: &http.Client{
			Transport: transport,
			// 不允许自动重定向：非 2xx/重定向都属于协议异常，不能被跟随到别的端口。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		requestTimeout: DefaultRequestTimeout,
	}, nil
}

// WithRequestTimeout 返回使用指定单请求超时的副本，仅供测试与明确的短探针使用。
func (c *Client) WithRequestTimeout(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	return &Client{baseURL: c.baseURL, http: c.http, requestTimeout: timeout}
}

// request 执行一次 GET/POST 并返回响应体，响应体上限为 MaxResponseBytes。
//
// 所有失败都折算成 typed Failure：caller cancel 与 deadline 分开，超过响应上限、半截响应和
// 非法 JSON 都归入 incompatible，调用方据此区分“端口上不是 Whistle”和“自己的实例坏了”。
func (c *Client) request(ctx context.Context, method, path string, form url.Values) ([]byte, *Failure) {
	return c.requestWithLimit(ctx, method, path, form, MaxResponseBytes)
}

// requestWithLimit 执行一次请求，并按调用方给定的响应上限读取正文。
//
// 只有 managed list 读回需要放宽上限（见 MaxListResponseBytes）；其余 endpoint 必须继续用
// MaxResponseBytes，否则一个异常大的 get-data/list 响应会悄悄吃掉内存。
func (c *Client) requestWithLimit(
	ctx context.Context,
	method, path string,
	form url.Values,
	responseLimit int,
) ([]byte, *Failure) {
	if ctx == nil {
		ctx = context.Background()
	}
	if responseLimit <= 0 {
		responseLimit = MaxResponseBytes
	}
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()

	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(requestCtx, method, c.baseURL+path, body)
	if err != nil {
		return nil, &Failure{Kind: FailureIncompatible, Reason: "REQUEST_BUILD_FAILED"}
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return nil, classifyTransportError(ctx, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, &Failure{Kind: FailureHTTP, Reason: "HTTP_STATUS_ERROR", StatusCode: response.StatusCode}
	}
	limited := io.LimitReader(response.Body, int64(responseLimit)+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, &Failure{Kind: FailureCancelled, Reason: "CONTROL_PROBE_CANCELLED"}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &Failure{Kind: FailureTimeout, Reason: "CONTROL_REQUEST_TIMEOUT"}
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, &Failure{Kind: FailureIncompatible, Reason: "RESPONSE_TRUNCATED"}
		}
		return nil, &Failure{Kind: FailureUnreachable, Reason: "CONTROL_UNREACHABLE"}
	}
	if len(data) > responseLimit {
		return nil, &Failure{Kind: FailureIncompatible, Reason: "RESPONSE_TOO_LARGE"}
	}
	return data, nil
}

// requestContext 把 per-request timeout 与 caller deadline 合并。
//
// 只能缩短 caller 的 deadline，绝不延长；这样 30 秒启动预算不会被 2 秒请求超时覆盖。
func (c *Client) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := c.requestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			// 已经过期也要给 NewRequestWithContext 一个可取消的 context；随后请求会立即失败。
			return context.WithTimeout(ctx, time.Nanosecond)
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	return context.WithTimeout(ctx, timeout)
}

// classifyTransportError 把 transport 错误折算成稳定的 Failure。
func classifyTransportError(caller context.Context, err error) *Failure {
	if errors.Is(err, context.Canceled) || errors.Is(caller.Err(), context.Canceled) {
		return &Failure{Kind: FailureCancelled, Reason: "CONTROL_PROBE_CANCELLED"}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(caller.Err(), context.DeadlineExceeded) {
		return &Failure{Kind: FailureTimeout, Reason: "CONTROL_REQUEST_TIMEOUT"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Failure{Kind: FailureTimeout, Reason: "CONTROL_REQUEST_TIMEOUT"}
	}
	return &Failure{Kind: FailureUnreachable, Reason: "CONTROL_UNREACHABLE"}
}

// stringsReader 避免为每个请求引入 bytes.Buffer。
type stringReader struct {
	value string
	index int
}

func stringsReader(value string) io.Reader { return &stringReader{value: value} }

func (r *stringReader) Read(target []byte) (int, error) {
	if r.index >= len(r.value) {
		return 0, io.EOF
	}
	copied := copy(target, r.value[r.index:])
	r.index += copied
	return copied, nil
}

// CloseIdleConnections 释放客户端的空闲连接；调用方须先停止本客户端上的读取。
// WithRequestTimeout 的副本共享连接池，调用方负责协调关闭时机。
func (c *Client) CloseIdleConnections() {
	c.http.CloseIdleConnections()
}
