package checkpoint4

// 本文件是采集正确性 harness 的本机 fixture：按 ID 决定应答，并把“实际收到了什么”写进账本。
//
// 职责边界：
//   - 只处理一个 http.Handler：不绑定端口、不启动 goroutine、不读临时目录；
//   - 记录的方法/URL/头/正文摘要来自真实到达 fixture 的请求，不复制发送侧的意图；
//   - 应答完全由账本里的 `CorrectnessResponsePlan` 决定，未知路径（背景噪声）返回固定 200。
//
// 为什么不保存请求正文：一次运行会有上千条、其中包含 3 MiB 正文；账本只保留 sha256 与长度，
// 既够逐字节核对，也不会让 harness 自己变成第二份流量缓存。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// CorrectnessReceipt 是 fixture 对一条请求的实际观察。
type CorrectnessReceipt struct {
	// ID 是从路径还原的记录 ID；未知路径为空。
	ID string `json:"id,omitempty"`
	// Method 是到达 fixture 的请求方法。
	Method string `json:"method"`
	// RequestURI 是原始 request-target（含 query）。
	RequestURI string `json:"requestUri"`
	// Path 与 Query 是 RequestURI 的分解。
	Path  string `json:"path"`
	Query string `json:"query"`
	// Headers 是 Go http server 解析后的头（名字已规范化，值保持到达顺序）。
	Headers map[string][]string `json:"headers"`
	// BodySHA256 与 BodyBytes 是请求正文摘要与长度；正文本身不保存。
	BodySHA256 string `json:"bodySha256"`
	BodyBytes  int    `json:"bodyBytes"`
	// At 是 fixture 收到请求的时刻。
	At string `json:"at"`
}

// Header 返回指定名字（大小写不敏感）的全部值。
func (r CorrectnessReceipt) Header(name string) []string {
	for key, values := range r.Headers {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

// CorrectnessRecorder 记录 fixture 收到的请求。
//
// 只追加、不修改；读取用快照，避免与在途请求竞态。
type CorrectnessRecorder struct {
	mu       sync.Mutex
	receipts map[string][]CorrectnessReceipt
	total    int
	unknown  int
}

// NewCorrectnessRecorder 构造空账本。
func NewCorrectnessRecorder() *CorrectnessRecorder {
	return &CorrectnessRecorder{receipts: map[string][]CorrectnessReceipt{}}
}

// record 追加一条观察。
func (r *CorrectnessRecorder) record(receipt CorrectnessReceipt) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total++
	if receipt.ID == "" {
		r.unknown++
	}
	r.receipts[receipt.ID] = append(r.receipts[receipt.ID], receipt)
}

// Receipts 返回某个 ID 的全部观察（按到达顺序）。
func (r *CorrectnessRecorder) Receipts(id string) []CorrectnessReceipt {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	values := r.receipts[id]
	out := make([]CorrectnessReceipt, len(values))
	copy(out, values)
	return out
}

// Total 返回 fixture 收到的请求总数（含未知路径）。
func (r *CorrectnessRecorder) Total() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Unknown 返回不能关联到账本的请求数（背景噪声）。
func (r *CorrectnessRecorder) Unknown() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknown
}

// ReceiptIDs 返回一组 ID 中至少到达过一次的数量。
//
// 只数“哪些账本请求到达过”，不数重复到达：replay 场景会为同一条 ID 产生第二次到达，那是
// 比较器单独核对的事实，不应让“账本请求都送达”这条不变量失败。
func (r *CorrectnessRecorder) ReceiptIDs(ids []string) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, id := range ids {
		if len(r.receipts[id]) > 0 {
			total++
		}
	}
	return total
}

// CorrectnessFixturePlan 把记录 ID 映射到账本应答。
type CorrectnessFixturePlan struct {
	mu    sync.RWMutex
	cases map[string]CorrectnessCase
	// origin 是这个 fixture 的绝对前缀（运行期由监听地址决定）。
	origin string
	// recorder 是实际到达账本。
	recorder *CorrectnessRecorder
}

// NewCorrectnessFixturePlan 用账本构造应答索引。
//
// ID 必须唯一：同一 ID 出现两次说明批次/桶/槽计算错了，直接报错而不是让后一条覆盖前一条。
func NewCorrectnessFixturePlan(cases []CorrectnessCase, origin string, recorder *CorrectnessRecorder) (*CorrectnessFixturePlan, error) {
	plan := &CorrectnessFixturePlan{cases: map[string]CorrectnessCase{}, origin: origin, recorder: recorder}
	for _, item := range cases {
		if _, exists := plan.cases[item.ID]; exists {
			return nil, fmt.Errorf("correctness: duplicate ledger id %q", item.ID)
		}
		plan.cases[item.ID] = item
	}
	return plan, nil
}

// Add 追加一条账本（wait 场景需要在启动 wait 后再发目标）。
func (p *CorrectnessFixturePlan) Add(item CorrectnessCase) error {
	if p == nil {
		return fmt.Errorf("correctness: fixture plan is nil")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.cases[item.ID]; exists {
		return fmt.Errorf("correctness: duplicate ledger id %q", item.ID)
	}
	p.cases[item.ID] = item
	return nil
}

// Lookup 按 ID 取账本。
func (p *CorrectnessFixturePlan) Lookup(id string) (CorrectnessCase, bool) {
	if p == nil {
		return CorrectnessCase{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	item, ok := p.cases[id]
	return item, ok
}

// Recorder 返回实际到达账本。
func (p *CorrectnessFixturePlan) Recorder() *CorrectnessRecorder {
	if p == nil {
		return nil
	}
	return p.recorder
}

// Origin 返回 fixture 的绝对 URL 前缀。
func (p *CorrectnessFixturePlan) Origin() string {
	if p == nil {
		return ""
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.origin
}

// SetOrigin 记住监听后的绝对前缀。
func (p *CorrectnessFixturePlan) SetOrigin(origin string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.origin = origin
}

// newCorrectnessFixtureHandler 构造 fixture 的 HTTP handler。
//
// 它不绑定端口，因此离线单测可以直接用一个假 ResponseWriter 覆盖应答形状（尤其是 abort/chunked），
// 不需要在沙箱里监听端口。
func newCorrectnessFixtureHandler(plan *CorrectnessFixturePlan) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// 正文最多读到 32 MiB：账本里最大的请求正文是 3 MiB，留足余量覆盖代理行为差异。
		body, _ := io.ReadAll(io.LimitReader(request.Body, 32<<20))
		_ = request.Body.Close()
		digest := sha256.Sum256(body)
		id, known := correctnessCaseIDFromPath(request.URL.Path)
		receipt := CorrectnessReceipt{
			ID:         id,
			Method:     request.Method,
			RequestURI: request.URL.RequestURI(),
			Path:       request.URL.Path,
			Query:      request.URL.RawQuery,
			Headers:    cloneHeaders(request.Header),
			BodySHA256: hex.EncodeToString(digest[:]),
			BodyBytes:  len(body),
			At:         FormatTime(time.Now()),
		}
		if !known {
			receipt.ID = ""
		}
		plan.Recorder().record(receipt)

		item, ok := plan.Lookup(id)
		if !known || !ok {
			// 背景噪声与未知路径：固定 200 JSON，不进入账本期望。
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(`{"ok":true}`))
			return
		}
		writeCorrectnessResponse(writer, request, item.Response)
	})
}

// cloneHeaders 复制 header 映射，避免请求结束后被复用。
func cloneHeaders(headers http.Header) map[string][]string {
	out := make(map[string][]string, len(headers))
	for name, values := range headers {
		copied := make([]string, len(values))
		copy(copied, values)
		out[name] = copied
	}
	return out
}

// writeCorrectnessResponse 按账本写出应答。
//
// 三种特殊形状（abort/chunked/HEAD）各自走独立分支：它们是本 harness 要覆盖的事实，不能靠
// http.Server 的默认行为“看起来差不多”来生成。
func writeCorrectnessResponse(writer http.ResponseWriter, request *http.Request, plan CorrectnessResponsePlan) {
	if plan.Abort {
		writeAbortedResponse(writer, plan)
		return
	}
	// 直接写 header map：Go 的 Set/Add 会规范化名字，而账本要求覆盖“大小写不同的同名头”。
	for _, header := range plan.Headers {
		writer.Header()[header.Name] = append(writer.Header()[header.Name], header.Value)
	}
	if plan.Delay > 0 {
		timer := time.NewTimer(plan.Delay)
		select {
		case <-request.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	status := plan.Status
	if status == 0 {
		status = http.StatusOK
	}
	if request.Method == http.MethodHead || status == http.StatusNoContent || status == http.StatusNotModified {
		// HEAD/204/304 不写正文；HEAD 的 Content-Length 已由账本显式给出。
		writer.WriteHeader(status)
		return
	}
	if plan.Chunked {
		writer.WriteHeader(status)
		flusher, _ := writer.(http.Flusher)
		body := plan.WireBody
		chunk := (len(body) + 2) / 3
		if chunk <= 0 {
			chunk = 1
		}
		for start := 0; start < len(body); start += chunk {
			end := start + chunk
			if end > len(body) {
				end = len(body)
			}
			_, _ = writer.Write(body[start:end])
			if flusher != nil {
				flusher.Flush()
			}
		}
		return
	}
	writer.WriteHeader(status)
	_, _ = writer.Write(plan.WireBody)
}

// writeAbortedResponse 写响应头与一小段正文后断开连接。
//
// 形状依据契约 §8：fixture 声明 Content-Length 8192，只写 16 字节左右就关连接；Whistle 记录
// reqError:true、res.statusCode 仍是 200（数字）、res.size 是已写出的字节数、没有正文。
func writeAbortedResponse(writer http.ResponseWriter, plan CorrectnessResponsePlan) {
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		// 不能 hijack 时退回一个普通响应并加诊断头：调用方会把“没有按契约中断”当成差异来源。
		writer.Header().Set("X-W2XC-Abort-Unsupported", "1")
		writer.WriteHeader(plan.Status)
		_, _ = writer.Write(plan.AbortPrefix)
		return
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	status := plan.Status
	if status == 0 {
		status = http.StatusOK
	}
	fmt.Fprintf(buffered, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	for _, header := range plan.Headers {
		fmt.Fprintf(buffered, "%s: %s\r\n", header.Name, header.Value)
	}
	fmt.Fprintf(buffered, "Connection: close\r\n\r\n")
	_, _ = buffered.Write(plan.AbortPrefix)
	_ = buffered.Flush()
	_ = connection.Close()
}
