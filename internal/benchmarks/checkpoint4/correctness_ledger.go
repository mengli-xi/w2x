package checkpoint4

// 本文件是采集正确性 harness 的真值账本：请求语料、fixture 应答计划与每条记录的期望事实。
//
// 职责边界：
//   - 只做纯计算：ID/路径/过滤式、请求与应答字节、期望的正文/状态/完整性；
//   - 不读 Whistle、不启动进程、不绑定端口、不解析 CLI 输出；
//   - 期望事实必须写成可复核的闭合结构，合法差异单独标 expected difference 并引用契约章节。
//
// 为什么期望值在账本里先算好：比较器只能接受“账本声明的期望”，不能自己放宽；不确定的形态显式
// 标为 Uncertain，由报告单列，而不是用模糊比较掩盖。

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// 契约来源。期望差异必须引用这里的章节，便于复核者在宿主机上重跑对应探针。
const (
	contractGetData = "docs/contracts/whistle-2.10.9-get-data.md"
	contractCompose = "docs/contracts/whistle-2.10.9-composer.md"
	contractModel   = "docs/traffic-model.md"
	contractCommand = "docs/traffic-commands.md"
	contractSource  = "docs/traffic-source.md"
	contractFilter  = "docs/traffic-filter.md"
	// contractRequestBody 是 Whistle 只对非 GET/HEAD/OPTIONS/CONNECT 转发正文的源码依据。
	//
	// 宿主机实测 GET 带正文时 fixture 收到 0 字节：hasRequestBody 把这些方法视为没有请求正文，
	// 既不转发也不记录；w2x 因 Content-Length>0 判必需正文并如实标 incomplete。
	contractRequestBody = "Whistle 2.10.9 lib/util/common.js:1647-1660 (hasRequestBody)"
)

// CorrectnessHeader 是一条按顺序设置的 header。
//
// 名字保留调用方拼写（fixture 与请求都按原样发出），比较时按小写归并；重复项与大小写不同的
// 同名 header 是必须覆盖的形状，不能先做 map 归并。
type CorrectnessHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// correctnessShapeName 是语料形状的稳定标识（报告与批量发送都用它）。
type correctnessShapeName string

// 语料形状。每个形状同时定义请求侧与 fixture 应答侧的事实。
const (
	shapeGetText          correctnessShapeName = "get-text"
	shapePostText         correctnessShapeName = "post-text"
	shapePut64KiB         correctnessShapeName = "put-64k"
	shapeDeleteEmpty      correctnessShapeName = "delete-empty"
	shapeHeadText         correctnessShapeName = "head-text"
	shapeOptionsEmpty     correctnessShapeName = "options-empty"
	shapePost1MiB         correctnessShapeName = "post-1m"
	shapePostBinary       correctnessShapeName = "post-binary"
	shapePostGzipRequest  correctnessShapeName = "post-gzip-request"
	shapeGetRedirect      correctnessShapeName = "get-301"
	shapeGetNotFound      correctnessShapeName = "get-404"
	shapeGetServerError   correctnessShapeName = "get-500"
	shapeGetSlow          correctnessShapeName = "get-slow"
	shapeGetAborted       correctnessShapeName = "get-aborted"
	shapeGetResponseNear  correctnessShapeName = "get-res-near-limit"
	shapeGetResponseOver  correctnessShapeName = "get-res-over-limit"
	shapeGetWithBody      correctnessShapeName = "get-with-body"
	shapePostEmpty        correctnessShapeName = "post-empty"
	shapeGetEmptyResponse correctnessShapeName = "get-empty-response"
	shapePostOverLimit    correctnessShapeName = "post-over-limit"
	shapeHeaderVariants   correctnessShapeName = "header-variants"
)

// correctnessAllShapes 是完整语料顺序（每条形状一次）。
func correctnessAllShapes() []correctnessShapeName {
	return []correctnessShapeName{
		shapeGetText,
		shapePostText,
		shapePut64KiB,
		shapeDeleteEmpty,
		shapeHeadText,
		shapeOptionsEmpty,
		shapePost1MiB,
		shapePostBinary,
		shapePostGzipRequest,
		shapeGetRedirect,
		shapeGetNotFound,
		shapeGetServerError,
		shapeGetSlow,
		shapeGetAborted,
		shapeGetResponseNear,
		shapeGetResponseOver,
		shapeGetWithBody,
		shapePostEmpty,
		shapeGetEmptyResponse,
		shapePostOverLimit,
		shapeHeaderVariants,
	}
}

// correctnessBulkShapes 是批量发送使用的轻量形状。
//
// 大正文、慢响应与中途断开保留在完整语料与抽样里：批量场景要发上千条，如果每条都带 1 MiB 或
// 2s 延迟，宿主机运行时间和 Whistle 保留内存都会被形状本身而不是对账逻辑支配。
func correctnessBulkShapes() []correctnessShapeName {
	return []correctnessShapeName{
		shapeGetText,
		shapePostText,
		shapePut64KiB,
		shapeDeleteEmpty,
		shapeGetNotFound,
		shapeGetServerError,
		shapePostBinary,
		shapePostEmpty,
		shapeGetEmptyResponse,
		shapePostGzipRequest,
	}
}

// correctnessCleanupShapes 是清理场景的极小形状（只关心记录是否存在）。
func correctnessCleanupShapes() []correctnessShapeName {
	return []correctnessShapeName{shapeGetText, shapeDeleteEmpty, shapeGetNotFound}
}

// correctnessNoiseShapes 是 wait 背景噪声的形状（小正文、不同状态码）。
func correctnessNoiseShapes() []correctnessShapeName {
	return []correctnessShapeName{
		shapeGetText,
		shapePut64KiB,
		shapeGetNotFound,
		shapeGetServerError,
		shapePostBinary,
		shapeDeleteEmpty,
	}
}

// CorrectnessResponsePlan 是 fixture 对一条请求的应答真值。
type CorrectnessResponsePlan struct {
	// Status 是 fixture 写出的状态码。
	Status int `json:"status"`
	// Headers 是按顺序写出的响应头（可重复、可含大小写差异）。
	Headers []CorrectnessHeader `json:"headers"`
	// WireBody 是真实写到连接上的字节；gzip 时是压缩后的字节。
	WireBody []byte `json:"-"`
	// RecordedBody 是 w2x 记录里应当出现的正文字节；gzip 响应是解压后的字节，
	// 被 Whistle 整段丢弃时是 nil。
	RecordedBody []byte `json:"-"`
	// Gzip 表示线上以 gzip 压缩发送（fixture 自己压缩）。
	Gzip bool `json:"gzip"`
	// Chunked 表示不设 Content-Length、分块发送。
	Chunked bool `json:"chunked"`
	// Abort 表示写完响应头与前缀后直接断开连接（契约 §8 的中断形状）。
	Abort bool `json:"abort"`
	// AbortPrefix 是断开前写出的正文字节。
	AbortPrefix []byte `json:"-"`
	// Delay 是写出响应前的固定延迟（慢响应）。
	Delay time.Duration `json:"delayMs"`
	// Redirect 是 301 的 Location 值。
	Redirect string `json:"redirect,omitempty"`
}

// CorrectnessBodyAlternative 是一种被接受的正文事实。
type CorrectnessBodyAlternative struct {
	// State 是投影里的 body state：available/empty/absent/unavailable/invalid-base64/truncated。
	State string `json:"state"`
	// Bytes 是 available/empty 时应当逐字节一致的正文。
	Bytes []byte `json:"-"`
	// Reason 是该分支必须出现的完整性 reason（空表示不得有 body 相关 reason）。
	Reason string `json:"reason,omitempty"`
	// ExpectedState 是该分支对应的记录 state。
	ExpectedState string `json:"expectedState"`
}

// CorrectnessBodyExpectation 是一侧正文的期望集合。
//
// Alternatives 多于一个表示契约没有把该形态收敛到唯一事实（例如 POST 空正文在 Whistle 里可能
// 是 body:""+base64:""，也可能是 body:false）；这样的分支必须在报告里单列，不能静默接受。
type CorrectnessBodyExpectation struct {
	Alternatives []CorrectnessBodyAlternative `json:"alternatives"`
	// Contract 是判定依据的契约章节。
	Contract string `json:"contract"`
	// Uncertain 表示契约未覆盖唯一分支，需要宿主机确认。
	Uncertain bool `json:"uncertain"`
	// Note 解释不确定点。
	Note string `json:"note,omitempty"`
}

// CorrectnessStateExpectation 是记录 state 与完整性 reason 的期望。
//
// AllowedReasons 是闭集合：任何未列出的 reason 都是不一致；RequiredReasons 必须全部出现。
type CorrectnessStateExpectation struct {
	State           string   `json:"state"`
	RequiredReasons []string `json:"requiredReasons"`
	AllowedReasons  []string `json:"allowedReasons"`
	// Contract 是判定依据。
	Contract string `json:"contract"`
}

// CorrectnessReplayPlan 是 replay 的可重放性事实。
type CorrectnessReplayPlan struct {
	// ContentEncoded 表示请求带 Content-Encoding（硬拒绝，契约 §4 + ADR 0018）。
	ContentEncoded bool `json:"contentEncoded"`
	// MethodRejectsBody 表示 GET/HEAD/OPTIONS/CONNECT 带非空正文（composer 丢弃正文）。
	MethodRejectsBody bool `json:"methodRejectsBody"`
	// WireBodyBytes 是原始请求正文长度。
	WireBodyBytes int `json:"wireBodyBytes"`
}

// CorrectnessReplayDecision 描述一次 replay 的预期结果。
type CorrectnessReplayDecision struct {
	// Supported 表示应当成功发出。
	Supported bool `json:"supported"`
	// RejectReason 是 TRAFFIC_SOURCE_INCOMPLETE 的 details.reason。
	RejectReason string `json:"rejectReason,omitempty"`
	// Contract 是判定依据。
	Contract string `json:"contract"`
}

// CorrectnessCase 是一条计划请求及其真值账本。
type CorrectnessCase struct {
	// ID 在本次运行内唯一，形如 <run>/<batch>/<bucket>/<slot>。
	ID string `json:"id"`
	// Batch 是并发/用途批次标识（c1、c8、c32、corpus、wa、pre…）。
	Batch string `json:"batch"`
	// Bucket 与 Slot 是清理场景的桶内坐标。
	Bucket int `json:"bucket"`
	Slot   int `json:"slot"`
	// Shape 是语料形状标识。
	Shape string `json:"shape"`
	// Method 是请求方法。
	Method string `json:"method"`
	// Path 是 fixture 的 URL 路径（含唯一 ID 段）。
	Path string `json:"path"`
	// Query 是附加的唯一 query（验证 query 保真）。
	Query string `json:"query"`
	// Absolute 是 fixture origin 补齐后的绝对 URL；由运行层在发送前写入。
	Absolute string `json:"-"`
	// RequestHeaders 是按顺序发出的请求头。
	RequestHeaders []CorrectnessHeader `json:"requestHeaders"`
	// WireBody 是真实发出的请求正文字节（gzip 请求是压缩后的字节）。
	WireBody []byte `json:"-"`
	// RecordedRequestBody 是 w2x 记录里应出现的请求正文字节（gzip 请求是解压后的字节）。
	RecordedRequestBody []byte `json:"-"`
	// Response 是 fixture 的应答真值。
	Response CorrectnessResponsePlan `json:"response"`
	// ExpectRequest 是请求正文的期望。
	ExpectRequest CorrectnessBodyExpectation `json:"expectRequest"`
	// ExpectResponse 是响应正文的期望。
	ExpectResponse CorrectnessBodyExpectation `json:"expectResponse"`
	// ExpectState 是记录 state 与完整性 reason 的期望。
	ExpectState CorrectnessStateExpectation `json:"expectState"`
	// ExpectStatus 是 summary 里应出现的状态码（中断记录仍是 200，契约 §8）。
	ExpectStatus int `json:"expectStatus"`
	// Replay 是 replay 的可重放性事实。
	Replay CorrectnessReplayPlan `json:"replay"`
	// Uncertain 表示该条包含契约未收敛的分支，报告需要单列观察结果。
	Uncertain bool `json:"uncertain"`
}

// ForwardedBody 返回 Whistle 实际转发到上游的请求正文字节。
//
// 依据 Whistle 2.10.9 `lib/util/common.js:1647-1660`：hasRequestBody 对 GET/HEAD/OPTIONS/CONNECT
// 返回 false，即使客户端带了 Content-Length>0 的正文，也不会转发。宿主机实测 fixture 收到 0 字节。
// 其它方法原样返回线上字节。
func (c CorrectnessCase) ForwardedBody() []byte {
	if methodRejectsBody(c.Method) {
		return nil
	}
	return c.WireBody
}

// AbsoluteURL 返回经 fixture origin 展开后的绝对 URL。
func (c CorrectnessCase) AbsoluteURL(origin string) string {
	return origin + c.Path + "?" + c.Query
}

// Filter 返回能精确命中这一条的过滤式（以 `/` 结尾，避免前缀命中相邻序号）。
func (c CorrectnessCase) Filter() string {
	return correctnessCaseFilter(c.ID)
}

// correctnessCaseFilter 把 ID（run/batch/bucket/slot）转换成唯一子串过滤式。
func correctnessCaseFilter(id string) string { return "/w2xc/" + id + "/" }

// correctnessBatchFilter 返回整个批次的过滤式。
func correctnessBatchFilter(run, batch string) string {
	return "/w2xc/" + run + "/" + batch + "/"
}

// correctnessBucketFilter 返回一个桶的过滤式（清理场景按桶统计）。
func correctnessBucketFilter(run, batch string, bucket int) string {
	return fmt.Sprintf("/w2xc/%s/%s/%04d/", run, batch, bucket)
}

// correctnessRunFilter 返回整个运行的过滤式。
func correctnessRunFilter(run string) string { return "/w2xc/" + run + "/" }

// correctnessNoisePath 返回背景噪声路径：与目标 ID 空间完全分离，filter 不应命中。
func correctnessNoisePath(run string, sequence int) string {
	return fmt.Sprintf("/w2xc-noise/%s/%06d/noise", run, sequence)
}

// correctnessCaseIDFromPath 从 fixture 路径还原记录 ID。
//
// 路径形状固定为 /w2xc/<run>/<batch>/<bucket>/<slot>/<shape>；用于把重放（同 URL）关联回账本。
func correctnessCaseIDFromPath(path string) (string, bool) {
	parts := strings.Split(path, "/")
	// ["", "w2xc", run, batch, bucket, slot, shape]
	if len(parts) != 7 || parts[0] != "" || parts[1] != "w2xc" {
		return "", false
	}
	for _, part := range parts[2:6] {
		if part == "" {
			return "", false
		}
	}
	if parts[6] == "" {
		return "", false
	}
	return strings.Join(parts[2:6], "/"), true
}

// correctnessCasePath 拼接 fixture 路径。
func correctnessCasePath(run, batch string, bucket, slot int, shape correctnessShapeName) string {
	return fmt.Sprintf("/w2xc/%s/%s/%04d/%02d/%s", run, batch, bucket, slot, shape)
}

// correctnessCaseID 拼接记录 ID。
func correctnessCaseID(run, batch string, bucket, slot int) string {
	return fmt.Sprintf("%s/%s/%04d/%02d", run, batch, bucket, slot)
}

// BuildCorrectnessCase 构造一条账本记录。
//
// extraHeaders 追加在形状自带的请求头之后（wait 的 header 过滤目标用它）。形状未知返回错误，
// 不静默退回某种默认形状。
func BuildCorrectnessCase(run, batch string, bucket, slot int, name correctnessShapeName,
	extraHeaders []CorrectnessHeader,
) (CorrectnessCase, error) {
	id := correctnessCaseID(run, batch, bucket, slot)
	path := correctnessCasePath(run, batch, bucket, slot, name)
	query := "w2xc=" + url.QueryEscape(id)
	c := CorrectnessCase{
		ID:     id,
		Batch:  batch,
		Bucket: bucket,
		Slot:   slot,
		Shape:  string(name),
		Path:   path,
		Query:  query,
		Method: "GET",
	}
	headers := []CorrectnessHeader{{Name: "X-W2XC-Case", Value: id}}
	plainText := func(label string) []byte {
		prefix := fmt.Sprintf("w2xc-%s:%s:", label, id)
		if len(prefix) >= 300 {
			return []byte(prefix)
		}
		return []byte(prefix + strings.Repeat("t", 300-len(prefix)))
	}
	jsonBody := func(label string) []byte {
		return []byte(fmt.Sprintf(`{"w2xc":"%s","kind":"%s","pad":"%s"}`, id, label, strings.Repeat("j", 80)))
	}
	padded := func(label string, size int) []byte {
		prefix := fmt.Sprintf("w2xc-%s:%s:", label, id)
		if len(prefix) >= size {
			return []byte(prefix[:size])
		}
		return []byte(prefix + strings.Repeat("p", size-len(prefix)))
	}
	binaryBody := func(label string) []byte {
		body := append([]byte(fmt.Sprintf("w2xc-%s:%s:", label, id)), 0x00, 0xff, 0xfe, 0x80)
		for len(body) < 512 {
			body = append(body, byte(len(body)%251))
		}
		return body[:512]
	}

	switch name {
	case shapeGetText:
		c.Response = plainResponse(id, fmt.Sprintf("w2xc-response:%s:get-text", id), "text/plain; charset=utf-8")
	case shapePostText:
		c.Method = "POST"
		c.WireBody = plainText("request")
		c.RecordedRequestBody = c.WireBody
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "text/plain; charset=utf-8"})
		c.Response = plainResponse(id, string(jsonBody("response")), "application/json")
	case shapePut64KiB:
		c.Method = "PUT"
		c.WireBody = padded("request", 64<<10)
		c.RecordedRequestBody = c.WireBody
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "application/octet-stream"})
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			WireBody:     padded("response-chunked", 4096),
			RecordedBody: padded("response-chunked", 4096),
			Chunked:      true,
		}
	case shapeDeleteEmpty:
		c.Method = "DELETE"
		c.Response = CorrectnessResponsePlan{Status: 204, Headers: responseHeaders(id, "")}
	case shapeHeadText:
		c.Method = "HEAD"
		body := []byte("w2xc-head-response:" + id)
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			WireBody:     nil, // HEAD 不写正文，Content-Length 由 fixture 显式设置为正文长度
			RecordedBody: nil,
		}
		// Content-Length 只是 header 事实；记录里没有正文（契约 §10 的 HEAD 语义）。
		c.Response.Headers = append(c.Response.Headers, CorrectnessHeader{Name: "Content-Length", Value: fmt.Sprint(len(body))})
	case shapeOptionsEmpty:
		c.Method = "OPTIONS"
		c.Response = CorrectnessResponsePlan{Status: 204, Headers: responseHeaders(id, "")}
	case shapePost1MiB:
		c.Method = "POST"
		c.WireBody = padded("request-1m", (1<<20)-1024)
		c.RecordedRequestBody = c.WireBody
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "application/octet-stream"})
		c.Response = plainResponse(id, fmt.Sprintf("w2xc-response:%s:post-1m", id), "text/plain; charset=utf-8")
	case shapePostBinary:
		c.Method = "POST"
		c.WireBody = binaryBody("request-binary")
		c.RecordedRequestBody = c.WireBody
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "application/octet-stream"})
		response := binaryBody("response-binary")
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "application/octet-stream"),
			WireBody:     response,
			RecordedBody: response,
		}
	case shapePostGzipRequest:
		c.Method = "POST"
		plain := []byte("w2xc-gzip-request:" + id + ":" + strings.Repeat("g", 128))
		c.WireBody = mustGzip(plain)
		// 契约 §4：Whistle 记录请求体前先解压，缓存里是解压后的字节。
		c.RecordedRequestBody = plain
		headers = append(headers,
			CorrectnessHeader{Name: "Content-Type", Value: "text/plain; charset=utf-8"},
			CorrectnessHeader{Name: "Content-Encoding", Value: "gzip"},
		)
		responsePlain := []byte("w2xc-gzip-response:" + id + ":" + strings.Repeat("z", 256))
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			WireBody:     mustGzip(responsePlain),
			RecordedBody: responsePlain,
			Gzip:         true,
		}
		c.Response.Headers = append(c.Response.Headers, CorrectnessHeader{Name: "Content-Encoding", Value: "gzip"})
	case shapeGetRedirect:
		location := fmt.Sprintf("/w2xc/%s/redirected", run)
		c.Response = CorrectnessResponsePlan{
			Status:   301,
			Headers:  append(responseHeaders(id, "text/plain; charset=utf-8"), CorrectnessHeader{Name: "Location", Value: location}),
			Redirect: location,
		}
	case shapeGetNotFound:
		c.Response = plainResponse(id, "w2xc-not-found:"+id, "text/plain; charset=utf-8")
		c.Response.Status = 404
	case shapeGetServerError:
		c.Response = plainResponse(id, string(jsonBody("server-error")), "application/json")
		c.Response.Status = 500
	case shapeGetSlow:
		c.Response = plainResponse(id, "w2xc-slow:"+id, "text/plain; charset=utf-8")
		c.Response.Delay = 2 * time.Second
	case shapeGetAborted:
		prefix := []byte("w2xc-aborted:" + id)
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			Abort:        true,
			AbortPrefix:  prefix,
			RecordedBody: nil,
		}
		c.Response.Headers = append(c.Response.Headers,
			CorrectnessHeader{Name: "Content-Length", Value: "8192"})
	case shapeGetResponseNear:
		body := padded("response-near-limit", (1<<20)-1024)
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			WireBody:     body,
			RecordedBody: body,
		}
	case shapeGetResponseOver:
		// Whistle 非 strict 路径的单侧正文上限是 1 MiB：超限时整段丢弃（契约 §10）。
		body := padded("response-over-limit", (1<<20)+1024)
		c.Response = CorrectnessResponsePlan{
			Status:       200,
			Headers:      responseHeaders(id, "text/plain; charset=utf-8"),
			WireBody:     body,
			RecordedBody: nil,
		}
	case shapeGetWithBody:
		c.WireBody = plainText("request-get-body")
		c.RecordedRequestBody = c.WireBody
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "text/plain; charset=utf-8"})
		c.Response = plainResponse(id, "w2xc-get-with-body:"+id, "text/plain; charset=utf-8")
	case shapePostEmpty:
		c.Method = "POST"
		c.WireBody = []byte{}
		c.RecordedRequestBody = nil
		c.Response = plainResponse(id, "w2xc-post-empty:"+id, "text/plain; charset=utf-8")
	case shapeGetEmptyResponse:
		c.Response = CorrectnessResponsePlan{Status: 200, Headers: responseHeaders(id, "")}
	case shapePostOverLimit:
		// 请求侧上限 1 MiB，3 MiB 是契约 §10 已实测的“整段丢弃”形状。
		c.Method = "POST"
		c.WireBody = padded("request-3m", 3<<20)
		c.RecordedRequestBody = nil
		headers = append(headers, CorrectnessHeader{Name: "Content-Type", Value: "application/octet-stream"})
		c.Response = plainResponse(id, "w2xc-post-over-limit:"+id, "text/plain; charset=utf-8")
	case shapeHeaderVariants:
		headers = append(headers,
			CorrectnessHeader{Name: "X-W2XC-Multi", Value: "one"},
			CorrectnessHeader{Name: "x-w2xc-multi", Value: "two"},
			CorrectnessHeader{Name: "X-W2XC-Orig-Case", Value: "MixedValue"},
		)
		response := plainResponse(id, string(jsonBody("header-variants")), "application/json")
		response.Headers = append(response.Headers,
			CorrectnessHeader{Name: "X-W2XC-Resp-Multi", Value: "one"},
			CorrectnessHeader{Name: "x-w2xc-resp-multi", Value: "two"},
			CorrectnessHeader{Name: "X-W2XC-Resp-Orig-Case", Value: "KeptCase"},
		)
		c.Response = response
	default:
		return CorrectnessCase{}, fmt.Errorf("correctness: unknown shape %q", name)
	}
	c.RequestHeaders = append(headers, extraHeaders...)
	c.ExpectStatus = c.Response.Status
	c.ExpectRequest = correctnessRequestExpectation(c)
	c.ExpectResponse = correctnessResponseExpectation(c)
	c.ExpectState = correctnessStateExpectation(c)
	c.Replay = CorrectnessReplayPlan{
		ContentEncoded:    hasHeader(c.RequestHeaders, "content-encoding"),
		MethodRejectsBody: methodRejectsBody(c.Method) && len(c.WireBody) > 0,
		WireBodyBytes:     len(c.WireBody),
	}
	c.Uncertain = c.ExpectRequest.Uncertain || c.ExpectResponse.Uncertain
	return c, nil
}

// plainResponse 构造 200 + 文本正文的应答。
//
// 每条应答都带本次记录的 `X-W2XC-Case` 头：比较器按账本头逐项核对，响应头缺失会直接成为差异，
// 而不是被“没选这个头”掩盖。
func plainResponse(id, body, contentType string) CorrectnessResponsePlan {
	return CorrectnessResponsePlan{
		Status:       200,
		Headers:      responseHeaders(id, contentType),
		WireBody:     []byte(body),
		RecordedBody: []byte(body),
	}
}

// responseHeaders 返回 fixture 应答的公共头（每条都带唯一 ID 便于定位）。
func responseHeaders(id, contentType string) []CorrectnessHeader {
	headers := []CorrectnessHeader{{Name: "X-W2XC-Case", Value: id}}
	if contentType != "" {
		headers = append([]CorrectnessHeader{{Name: "Content-Type", Value: contentType}}, headers...)
	}
	return headers
}

// mustGzip 返回确定性 gzip 字节（Go 的 gzip writer 默认不写时间戳）。
func mustGzip(body []byte) []byte {
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(body); err != nil {
		panic("correctness: gzip write: " + err.Error())
	}
	if err := writer.Close(); err != nil {
		panic("correctness: gzip close: " + err.Error())
	}
	return buffer.Bytes()
}

// correctnessRequestExpectation 计算请求正文的期望。
func correctnessRequestExpectation(c CorrectnessCase) CorrectnessBodyExpectation {
	switch {
	case c.Shape == string(shapePostOverLimit):
		// 契约 §10：请求侧 1 MiB 上限，3 MiB 请求正文整段丢弃，记录只剩字节信号。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "unavailable", Reason: "body-missing", ExpectedState: "incomplete",
			}},
			Contract: contractGetData + " §10（请求正文上限 1 MiB，超限整段丢弃）",
		}
	case c.Shape == string(shapeGetWithBody):
		// GET 带正文：Whistle 的 hasRequestBody 把 GET/HEAD/OPTIONS/CONNECT 视为没有请求正文，
		// 不转发也不记录；w2x 因 Content-Length>0 判为必需正文，如实报 unavailable + body-missing。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "unavailable", Reason: "body-missing", ExpectedState: "incomplete",
			}},
			Contract: contractRequestBody + " / " + contractModel + " §3.6（必需正文缺失）",
		}
	case c.Shape == string(shapePostGzipRequest):
		// 契约 §4：请求体被记录前先解压，缓存里是解压后的字节。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "available", Bytes: c.RecordedRequestBody, ExpectedState: "complete",
			}},
			Contract: contractCompose + " §4（gzip 请求体存解压后字节）",
		}
	case len(c.WireBody) == 0 && methodRejectsBody(c.Method):
		// GET/HEAD/OPTIONS/CONNECT 没有正文，且 headers 完整、无 Content-Length>0：§3.6 第 4 条判 absent。
		// 原来只有四个显式形状走这个分支，其余 GET 形状落到 default，被误期望成 available(0 bytes)。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "absent", ExpectedState: "complete",
			}},
			Contract: contractModel + " §3.6 第 4 条（非必需正文缺失判 absent）",
		}
	case c.Shape == string(shapePostEmpty) || c.Shape == string(shapeDeleteEmpty):
		return emptyRequestExpectation()
	default:
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "available", Bytes: c.RecordedRequestBody, ExpectedState: "complete",
			}},
			Contract: contractModel + " §3.6（正文完整保留）",
		}
	}
}

// emptyRequestExpectation 表达“非 GET/HEAD/OPTIONS 的空正文”的期望。
//
// 宿主机实测 Whistle 2.10.9 对零长请求写 body:false + size:0；w2x 曾把它判成 unavailable +
// body-missing，已判定为产品缺陷（cp5-emptybody 修复）。修复后应记录为 empty 并保持 complete；
// 本 harness 只接受这一条分支，修复合入前运行会失败，这是预期的。
func emptyRequestExpectation() CorrectnessBodyExpectation {
	return CorrectnessBodyExpectation{
		Alternatives: []CorrectnessBodyAlternative{
			{State: "empty", Bytes: []byte{}, ExpectedState: "complete"},
		},
		Contract: contractModel + " §3.6 第 3/5 条（零长正文记录为 empty）",
	}
}

// correctnessResponseExpectation 计算响应正文的期望。
func correctnessResponseExpectation(c CorrectnessCase) CorrectnessBodyExpectation {
	switch c.Shape {
	case string(shapeHeadText), string(shapeDeleteEmpty), string(shapeOptionsEmpty):
		// RFC 9110：HEAD、204 明确没有响应正文。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{State: "absent", ExpectedState: "complete"}},
			Contract:     contractModel + " §3.6（HEAD/204 可证明无响应正文）",
		}
	case string(shapeGetEmptyResponse):
		return emptyResponseExpectation()
	case string(shapeGetRedirect):
		// 301 不在 provably-absent 列表里；fixture 不写正文，线上形状同样是未收敛分支。
		return emptyResponseExpectation()
	case string(shapeGetAborted):
		// 契约 §8：上游在响应头后断开，记录 reqError:true、res.statusCode 仍是 200、没有正文。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "unavailable", Reason: "body-missing", ExpectedState: "aborted",
			}},
			Contract: contractGetData + " §8（上游中途断开的记录形状）",
		}
	case string(shapeGetResponseOver):
		// 契约 §10：响应侧 1 MiB 上限，超限整段丢弃，记录只剩 res.size。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "unavailable", Reason: "body-missing", ExpectedState: "incomplete",
			}},
			Contract: contractGetData + " §10（响应正文上限 1 MiB，超限整段丢弃）",
		}
	case string(shapePostGzipRequest):
		// 契约 §4/§6：响应体解压后记录，且 gzip 正文可能晚于 endTime 出现（harness 有界重读 detail）。
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "available", Bytes: c.Response.RecordedBody, ExpectedState: "complete",
			}},
			Contract: contractGetData + " §6/§10（gzip 响应体解压后记录）",
		}
	default:
		return CorrectnessBodyExpectation{
			Alternatives: []CorrectnessBodyAlternative{{
				State: "available", Bytes: c.Response.RecordedBody, ExpectedState: "complete",
			}},
			Contract: contractModel + " §3.6（正文完整保留）",
		}
	}
}

// emptyResponseExpectation 表达“200/301 没有响应正文”的期望。
//
// 与请求侧同理：w2x 把 body:false + size:0 判成 unavailable 是产品缺陷（cp5-emptybody）；修复后
// 应记录为 empty 并保持 complete。harness 只接受 empty，修复合入前运行会失败，这是预期的。
func emptyResponseExpectation() CorrectnessBodyExpectation {
	return CorrectnessBodyExpectation{
		Alternatives: []CorrectnessBodyAlternative{
			{State: "empty", Bytes: []byte{}, ExpectedState: "complete"},
		},
		Contract: contractModel + " §3.6 第 3/5 条（零长正文记录为 empty）",
	}
}

// correctnessStateExpectation 计算 state 与完整性 reason 的期望。
func correctnessStateExpectation(c CorrectnessCase) CorrectnessStateExpectation {
	expectation := CorrectnessStateExpectation{
		State:           "complete",
		RequiredReasons: []string{},
		AllowedReasons:  []string{},
		Contract:        contractModel + " §3.1/§4",
	}
	if c.Shape == string(shapeGetAborted) {
		expectation.State = "aborted"
		expectation.RequiredReasons = []string{"body-missing"}
		expectation.AllowedReasons = []string{"body-missing"}
		return expectation
	}
	// 响应正文被整段丢弃：state 由 completeness 推导为 incomplete。
	if c.Shape == string(shapeGetResponseOver) || c.Shape == string(shapePostOverLimit) ||
		c.Shape == string(shapeGetWithBody) {
		expectation.State = "incomplete"
		expectation.RequiredReasons = []string{"body-missing"}
		expectation.AllowedReasons = []string{"body-missing"}
	}
	return expectation
}

// appendUnique 追加不重复的字符串。
func appendUnique(target []string, values ...string) []string {
	for _, value := range values {
		found := false
		for _, existing := range target {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			target = append(target, value)
		}
	}
	return target
}

// hasHeader 判断（大小写不敏感的）header 名是否存在。
func hasHeader(headers []CorrectnessHeader, name string) bool {
	for _, header := range headers {
		if strings.EqualFold(header.Name, name) {
			return true
		}
	}
	return false
}

// methodRejectsBody 与 composer 的 hasRequestBody 判据一致（契约 §3）。
func methodRejectsBody(method string) bool {
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "OPTIONS", "CONNECT":
		return true
	default:
		return false
	}
}

// ReplayDecision 根据读取到的请求正文状态判定 replay 的预期结果。
//
// 顺序按 traffic-commands.md §5.2 的发送前复核表：request-content-encoded 先于 request.body。
func (c CorrectnessCase) ReplayDecision(observedRequestBodyState string) CorrectnessReplayDecision {
	if c.Replay.ContentEncoded {
		return CorrectnessReplayDecision{
			Supported:    false,
			RejectReason: "request-content-encoded",
			Contract:     contractCommand + " §5.2 / " + contractCompose + " §4",
		}
	}
	switch observedRequestBodyState {
	case "available", "empty", "absent":
	default:
		return CorrectnessReplayDecision{
			Supported:    false,
			RejectReason: "request.body",
			Contract:     contractCommand + " §5.2（正文不可用/截断不能重放）",
		}
	}
	if c.Replay.MethodRejectsBody {
		return CorrectnessReplayDecision{
			Supported:    false,
			RejectReason: "composer-method-body-unsupported",
			Contract:     contractCommand + " §5.2 / " + contractCompose + " §3",
		}
	}
	return CorrectnessReplayDecision{Supported: true, Contract: contractCommand + " §5.2"}
}

// BuildCorrectnessBatch 构造一个批次的前 count 条请求（按 shapes 循环）。
func BuildCorrectnessBatch(run, batch string, count int, shapes []correctnessShapeName) []CorrectnessCase {
	if count <= 0 || len(shapes) == 0 {
		return nil
	}
	cases := make([]CorrectnessCase, 0, count)
	for index := 0; index < count; index++ {
		name := shapes[index%len(shapes)]
		built, err := BuildCorrectnessCase(run, batch, index/100, index%100, name, nil)
		if err != nil {
			// 形状表是编译期常量；未知形状是编程错误，不能静默跳过一条请求。
			panic("correctness: " + err.Error())
		}
		cases = append(cases, built)
	}
	return cases
}

// BuildCorrectnessCorpus 构造完整语料（每种形状一次）。
func BuildCorrectnessCorpus(run, batch string) []CorrectnessCase {
	shapes := correctnessAllShapes()
	cases := make([]CorrectnessCase, 0, len(shapes))
	for index, name := range shapes {
		built, err := BuildCorrectnessCase(run, batch, index/100, index%100, name, nil)
		if err != nil {
			panic("correctness: " + err.Error())
		}
		cases = append(cases, built)
	}
	return cases
}

// CorrectnessCorpusShapes 返回完整语料的形状名（报告覆盖矩阵使用）。
func CorrectnessCorpusShapes() []string {
	shapes := correctnessAllShapes()
	names := make([]string, 0, len(shapes))
	for _, shape := range shapes {
		names = append(names, string(shape))
	}
	return names
}

// CorrectnessBulkShapes 返回批量形状名（报告覆盖矩阵使用）。
func CorrectnessBulkShapes() []string {
	shapes := correctnessBulkShapes()
	names := make([]string, 0, len(shapes))
	for _, shape := range shapes {
		names = append(names, string(shape))
	}
	return names
}

// CorrectnessCleanupShapes 返回清理场景使用的形状名。
func CorrectnessCleanupShapes() []string {
	shapes := correctnessCleanupShapes()
	names := make([]string, 0, len(shapes))
	for _, shape := range shapes {
		names = append(names, string(shape))
	}
	return names
}

// BuildCorrectnessNoiseCase 构造一条背景噪声（不属于账本目标，不参与对账）。
//
// 返回的请求事实可以复用发送函数；它没有期望值，因为噪声只用于制造持续流量。
func BuildCorrectnessNoiseCase(run string, sequence int, name correctnessShapeName) (CorrectnessCase, error) {
	index := sequence
	built, err := BuildCorrectnessCase(run, "noise", index/100, index%100, name, nil)
	if err != nil {
		return CorrectnessCase{}, err
	}
	// 噪声路径整体换到独立前缀下：wait 的过滤式不会命中它，fixture 也不需要按 ID 应答。
	built.Path = correctnessNoisePath(run, sequence)
	built.Query = fmt.Sprintf("noise=%d", sequence)
	built.ID = fmt.Sprintf("%s/noise/%06d", run, sequence)
	return built, nil
}

// stringPointerIfNotEmpty 返回非空字符串指针；空串返回 nil（与投影里的 null 一致）。
func stringPointerIfNotEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// sha256Hex 返回字节串的十六进制 sha256。
func sha256Hex(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

// correctnessBase64 是账本与解码共用的 canonical base64。
func correctnessBase64(body []byte) string { return base64.StdEncoding.EncodeToString(body) }

// CorrectnessBodySHA256 暴露账本正文摘要，供比较器与测试复用。
func CorrectnessBodySHA256(body []byte) string { return sha256Hex(body) }

// correctnessBodyDecoded 解码投影里的正文（utf8 或 base64）。
func correctnessBodyDecoded(encoding string, data string) ([]byte, error) {
	switch encoding {
	case "utf8":
		return []byte(data), nil
	case "base64":
		return base64.StdEncoding.DecodeString(data)
	default:
		return nil, fmt.Errorf("correctness: unknown body encoding %q", encoding)
	}
}
