package getdata

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"
)

// TimeoutProfile 是一次只读查询的三档时限。
//
// 三档分别约束“headers 到没到”（FirstByte）、“响应体还活不活跃”（ChunkIdle）和“这次查询总共
// 能挂多久”（Deadline）；默认值不是 SLA，而是防止单次只读请求永久挂住调用方。
type TimeoutProfile struct {
	// FirstByte 是首字节（响应头）时限。
	FirstByte time.Duration
	// ChunkIdle 是相邻两次读到字节之间的最大间隔。
	ChunkIdle time.Duration
	// Deadline 是整次调用（含发现请求的页大小重试）的总时限。
	Deadline time.Duration
}

const (
	defaultFirstByteTimeout = 30 * time.Second
	defaultChunkIdleTimeout = 15 * time.Second
	defaultRequestDeadline  = 120 * time.Second
	// DefaultMaxResponseBytes 是单次 get-data 响应体的解码后字节上限。
	// 一个满页 100 条记录可能包含大量 base64 正文，解码后上限为 64 MiB。
	DefaultMaxResponseBytes int64 = 64 << 20
)

// DefaultTimeoutProfile 返回历史查询（search/detail/replay）沿用的时限档位。
//
// 30s/15s/120s 的量级按“一次性读完一页最多 64 MiB 正文”的历史查询选的；
// 新请求观察不要用它，见 ObservationTimeoutProfile。
func DefaultTimeoutProfile() TimeoutProfile {
	return TimeoutProfile{
		FirstByte: defaultFirstByteTimeout,
		ChunkIdle: defaultChunkIdleTimeout,
		Deadline:  defaultRequestDeadline,
	}
}

// ObservationTimeoutProfile 返回新请求观察轮询用的短时限档位：首字节 5s、chunk 空闲 2s、
// 总时限 10s。
//
// 取值依据（契约 §15.4、§15.7、ADR 0019 R30）：
//   - 首字节 5s：Whistle 是本机进程，空闲一轮响应只有约 1.8 KB（§15.7）；5s 覆盖进程调度、
//     GC 与并发观察者的排队，同时把“源已经卡住”的发现时间从 30s 压到两轮轮询量级。
//   - chunk 空闲 2s：压缩正文晚到实测 p99 37–51ms、max 54ms（§15.4），R30 的有界重读窗口是
//     500ms；2s 是它的 4 倍，任一相邻字节间隔超过它已不属于“正文晚到”，继续等只是延后
//     识别源故障。
//   - 总时限 10s：首字节 5s 之外还留一页（含 64 MiB 上限内的正文）在本机读完的余量；单轮超过
//     10s 时观察层应当按源故障结束，而不是继续占着 deadline 和 goroutine。
//
// 这三档只影响本客户端的 I/O 边界，不改变任何上游查询形状。
func ObservationTimeoutProfile() TimeoutProfile {
	return TimeoutProfile{
		FirstByte: 5 * time.Second,
		ChunkIdle: 2 * time.Second,
		Deadline:  10 * time.Second,
	}
}

// withDefaults 用默认档位补齐零值字段，负值表示配置错误。
//
// 逐字段补齐而不是整体替换，调用方只关心其中一档时不必重复另外两档；负值不当作“未指定”，
// 否则拼错单位（例如 -1ns）会静默退回默认值。
func (p TimeoutProfile) withDefaults() (TimeoutProfile, error) {
	defaults := DefaultTimeoutProfile()
	firstByte, err := positiveDuration(p.FirstByte, defaults.FirstByte, "$.timeouts.firstByte")
	if err != nil {
		return TimeoutProfile{}, err
	}
	chunkIdle, err := positiveDuration(p.ChunkIdle, defaults.ChunkIdle, "$.timeouts.chunkIdle")
	if err != nil {
		return TimeoutProfile{}, err
	}
	deadline, err := positiveDuration(p.Deadline, defaults.Deadline, "$.timeouts.deadline")
	if err != nil {
		return TimeoutProfile{}, err
	}
	return TimeoutProfile{FirstByte: firstByte, ChunkIdle: chunkIdle, Deadline: deadline}, nil
}

// controlURLPattern 只接受 loopback IPv4 控制地址，避免把查询发给远端主机。
var controlURLPattern = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})$`)

// Options 是 Client 的构造参数。
//
// ControlURL 必须精确形如 http://127.0.0.1:<port>。HTTPClient 是 transport 注入点：
// 为 nil 时使用不读取代理环境变量的默认 transport；注入时复制该 client 并禁止跟随
// 重定向，保证请求不会离开 loopback。Timeouts 为 nil 时用 DefaultTimeoutProfile()，
// 其中的零值字段补默认档位、负值按配置错误拒绝。MaxResponseBytes 传 0 表示默认值。
type Options struct {
	ControlURL       string
	HTTPClient       *http.Client
	Timeouts         *TimeoutProfile
	MaxResponseBytes int64
}

// Client 是只读 get-data 客户端。可并发使用；每个请求独立计时和取消。
type Client struct {
	endpoint   string
	httpClient *http.Client
	firstByte  time.Duration
	chunkIdle  time.Duration
	deadline   time.Duration
	maxBytes   int64
}

// New 构造客户端。
//
// 控制地址或时限/上限非法时返回 configuration-invalid，不发出请求。时限档位在构造期固定：
// 同一个 Client 的每轮请求共用一套档位，观察轮询需要短档位时用 ObservationTimeoutProfile()
// 单独构造，不改历史查询客户端的默认值。
func New(opts Options) (*Client, error) {
	control, err := parseControlURL(opts.ControlURL)
	if err != nil {
		return nil, err
	}
	profile := DefaultTimeoutProfile()
	if opts.Timeouts != nil {
		resolved, profileErr := opts.Timeouts.withDefaults()
		if profileErr != nil {
			return nil, profileErr
		}
		profile = resolved
	}
	maxBytes := opts.MaxResponseBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	if maxBytes < 0 {
		return nil, newError(ReasonConfigurationInvalid, "$.maxResponseBytes")
	}
	return &Client{
		endpoint:   control + "/cgi-bin/get-data",
		httpClient: buildHTTPClient(opts.HTTPClient),
		firstByte:  profile.FirstByte,
		chunkIdle:  profile.ChunkIdle,
		deadline:   profile.Deadline,
		maxBytes:   maxBytes,
	}, nil
}

// Do 执行一次查询并按请求类别严格解析响应。
//
// 所有本地失败都返回 *Error；ctx 取消会立即中止正在进行或等待中的 HTTP 请求，
// 并映射成 cancelled。发现请求的 count 是上限而不是承诺：响应超过字节上限时按页大小减半
// 重试（最小到 1），让一页仍能返回记录而不是整页失败；减到 1 仍超限才返回
// response-too-large，绝不跳过记录。实际页大小写在 Response.PageSize。
func (c *Client) Do(ctx context.Context, request Request) (*Response, error) {
	if ctx == nil {
		return nil, newError(ReasonRequestInvalid, "$.context")
	}
	if err := request.validate(); err != nil {
		return nil, err
	}
	// 总时限覆盖所有重试尝试：缝隙里的每次重读不能各自重新计时，否则一次查询可能挂住
	// 若干倍于 RequestDeadline 的时间。
	deadlineCtx, cancelDeadline := context.WithTimeout(ctx, c.deadline)
	defer cancelDeadline()
	attempt := request
	for {
		response, err := c.execute(deadlineCtx, attempt)
		var failure *Error
		if errors.As(err, &failure) && failure.Reason() == ReasonResponseTooLarge &&
			attempt.kind == KindDiscover && attempt.count > MinDiscoverCount {
			attempt = attempt.withCount(attempt.count / 2)
			continue
		}
		return response, err
	}
}

// execute 发出一次 get-data 请求并解析响应。
//
// 首字节、chunk 空闲与调用方取消只取消这一层 requestCtx；总时限由 Do 的 deadlineCtx 承担，
// 这样能用 context.Cause 区分本地时限、总时限与调用方取消。
func (c *Client) execute(deadlineCtx context.Context, request Request) (*Response, error) {
	params := request.query()
	target := c.endpoint + "?" + params.Encode()
	requestCtx, cancelRequest := context.WithCancelCause(deadlineCtx)
	defer cancelRequest(nil)

	// HTTP 请求必须绑定 requestCtx，而不是调用方 ctx；否则首字节/chunk 空闲/总时限
	// 的取消传不到 transport，阻塞中的 Read 会一直挂住。
	httpRequest, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, newErrorWithCause(err, ReasonRequestInvalid, "$")
	}
	httpRequest.Header.Set("Accept", "application/json")

	var headersReceived atomic.Bool
	firstByteTimer := time.AfterFunc(c.firstByte, func() {
		// headers 已到达时不再取消：错误 Stop 与回调竞争不能误杀已经开始的响应体读取。
		if !headersReceived.Load() {
			cancelRequest(errFirstByteTimeout)
		}
	})
	response, err := c.httpClient.Do(httpRequest)
	headersReceived.Store(true)
	firstByteTimer.Stop()
	if err != nil {
		return nil, abortError(requestCtx, err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// 有界丢弃错误响应体，避免连接无法复用；响应内容不进入错误输出。
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, &Error{reason: ReasonHTTPError, path: "$", httpStatus: response.StatusCode}
	}
	if response.ContentLength > c.maxBytes {
		return nil, newError(ReasonResponseTooLarge, "$")
	}
	body, readErr := c.readBody(requestCtx, cancelRequest, response.Body)
	if readErr != nil {
		return nil, readErr
	}
	return parseResponse(body, request)
}

// readBody 逐块读取并同时施加 chunk 空闲时限与总字节上限。
//
// 用 AfterFunc 在阻塞 Read 期间取消请求 context，让 transport 主动关闭连接；
// 不另起读 goroutine，避免取消后残留读取者。
func (c *Client) readBody(ctx context.Context, cancel context.CancelCauseFunc, body io.Reader) ([]byte, *Error) {
	buffer := make([]byte, 32*1024)
	var out bytes.Buffer
	for {
		idleTimer := time.AfterFunc(c.chunkIdle, func() { cancel(errChunkIdleTimeout) })
		n, err := body.Read(buffer)
		idleTimer.Stop()
		if n > 0 {
			if int64(out.Len())+int64(n) > c.maxBytes {
				return nil, newError(ReasonResponseTooLarge, "$")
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

// 本地取消原因使用独立哨兵；不回显 URL/ID/正文。
var (
	errFirstByteTimeout = errors.New("getdata: first byte timeout")
	errChunkIdleTimeout = errors.New("getdata: chunk idle timeout")
)

// abortError 把 HTTP 层错误映射成稳定原因。
//
// context.Cause 是唯一可靠来源：transport 返回的错误可能被包装多次，直接看
// 错误文本会误判；调用方取消与本地时限在这里分开。
//
// 连接建立失败单独报 source-unreachable（契约 §15.9）：Session 被 stop/kill 后端口不再监听，
// 观察层必须把它当成“源不可达”并按源故障结束，而不是当成“这一轮没有新请求”或解析失败。
func abortError(ctx context.Context, cause error) *Error {
	causeErr := context.Cause(ctx)
	switch {
	case errors.Is(causeErr, errFirstByteTimeout), errors.Is(causeErr, errChunkIdleTimeout), errors.Is(causeErr, context.DeadlineExceeded):
		return newErrorWithCause(causeErr, ReasonRequestTimeout, "$")
	case errors.Is(causeErr, context.Canceled):
		return newErrorWithCause(causeErr, ReasonCancelled, "$")
	case isDialFailure(cause):
		return newErrorWithCause(cause, ReasonSourceUnreachable, "$")
	default:
		return newErrorWithCause(cause, ReasonRequestFailed, "$")
	}
}

// isDialFailure 判断错误是否来自连接建立阶段。
//
// 按 *net.OpError 的 Op 判断，而不是匹配错误文本或某个具体 errno：连接被拒、无路由、
// 名字解析失败都属于“源不可达”，而响应读取中途断开（reset/EOF）不是。本机控制地址只在
// loopback 上，这类失败在此上下文里没有第二种解释。
func isDialFailure(cause error) bool {
	var opErr *net.OpError
	return errors.As(cause, &opErr) && opErr.Op == "dial"
}

// parseControlURL 严格解析 loopback 控制地址。
func parseControlURL(value string) (string, error) {
	match := controlURLPattern.FindStringSubmatch(value)
	if match == nil {
		return "", newError(ReasonConfigurationInvalid, "$.controlUrl")
	}
	port, err := strconv.Atoi(match[1])
	if err != nil || port < 1 || port > 65535 {
		return "", newError(ReasonConfigurationInvalid, "$.controlUrl")
	}
	return value, nil
}

// positiveDuration 把 0 解释为默认值，负值视为配置错误。
func positiveDuration(value, fallback time.Duration, path string) (time.Duration, error) {
	if value == 0 {
		return fallback, nil
	}
	if value < 0 {
		return 0, newError(ReasonConfigurationInvalid, path)
	}
	return value, nil
}

// buildHTTPClient 准备隔离的 HTTP 客户端。
//
// 默认 transport 关闭环境代理，保证控制请求不会因 HTTP_PROXY 被转发到外部；
// 注入的 client 复制后禁止重定向，避免 loopback 控制地址被 3xx 引到别处。
//
// 默认 transport 还显式关闭 HTTP 压缩（DisableCompression），请求不带 Accept-Encoding: gzip：
// Whistle 的 get-data 在响应 JSON 超过 512 字节且客户端接受 gzip 时整页压缩
// （`lib/util/common.js` 的 sendGzip，约 1452 行），压缩发生在本机唯一的事件循环里，w2x 拿到
// 后还要再解压一次；两端都在 loopback，省下的传输字节不值这份 CPU。宿主实测缓存 500 条
// 约 1 MiB 正文、按 23 条一页翻完全部 22 页：带 gzip 共 14.7s（其中 12.5s 在等 Whistle 出首字节），
// 不带 gzip 共 1.9s。不压缩时 Content-Length 就是
// 解码后 JSON 的字节数，超过上限仍在读正文前拒绝；读到的字节数（例如 `traffic wait` 的
// ReadBytes 计数）本来就是解压后的 JSON 实体长度，这里不压缩只是让“线上字节”等于它。
// 注入的 client 保持调用方自己的策略，不由这里改写。
func buildHTTPClient(injected *http.Client) *http.Client {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if injected != nil {
		cloned := *injected
		// 即使调用方提供了自己的重定向策略，也不允许控制请求离开 loopback。
		cloned.CheckRedirect = noRedirect
		return &cloned
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{CheckRedirect: noRedirect}
	}
	clonedTransport := transport.Clone()
	clonedTransport.Proxy = nil
	// 见函数注释：loopback 上让 Whistle 压、自己解只是白费 CPU；字节上限由 Content-Length
	// 与逐块累计共同保证，不依赖压缩后的长度。
	clonedTransport.DisableCompression = true
	return &http.Client{Transport: clonedTransport, CheckRedirect: noRedirect}
}

// CloseIdleConnections 释放客户端的空闲连接；调用方须先停止本客户端上的读取。
// 注入 HTTP client 时连接池可能由调用方共享，调用方负责协调关闭时机。
func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}
