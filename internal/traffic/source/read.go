package source

import (
	"context"
	"errors"

	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/whistlesource"
	"w2x/internal/whistle/getdata"
)

// ReadResult 是一次按 ID 读取的结果。
type ReadResult struct {
	// Capture 是规范化后的记录。
	Capture capture.Capture
	// Source 是本次读取的源引用。
	Source Source
}

// Read 按 traffic-id 读取当前缓存里的一条记录。
//
// 读取用 `ids=<id>` 且不带 status：status 刷新会删掉 url、请求头与响应头（契约 §4），detail/replay
// 需要完整事实。找不到返回 `TRAFFIC_NOT_FOUND`（ADR 0018 R27）；记录存在但不足以构成 capture 时
// 返回 `TRAFFIC_SOURCE_INCOMPLETE`，不伪造空 body 或用同 URL 的另一条记录顶替。
//
// traffic-id 形状在这里也再校验一次：命令层已在准入之前校验过（usage 错误必须先报），这一层是
// 防止其他调用方绕过。
func (r *Reader) Read(ctx context.Context, trafficID string) (ReadResult, error) {
	valid, err := ValidateTrafficID(trafficID)
	if err != nil {
		return ReadResult{}, err
	}
	run, err := r.Admit(ctx)
	if err != nil {
		return ReadResult{}, err
	}
	client, err := r.client(run)
	if err != nil {
		return ReadResult{}, err
	}
	started := r.now()
	request, requestErr := getdata.NewRefreshRequest([]string{valid}, nil)
	if requestErr != nil {
		return ReadResult{}, GetDataFailure(requestErr)
	}
	response, doErr := client.Do(ctx, request)
	if doErr != nil {
		return ReadResult{}, GetDataFailure(doErr)
	}
	record, ok := response.Records[valid]
	if !ok {
		return ReadResult{}, trafficNotFoundError(valid)
	}
	normalized, normalizeErr := capture.Normalize(whistlesource.FromRecord(record), r.deps.Limits.Capture)
	if normalizeErr != nil {
		var failure *capture.NormalizationError
		path := "$"
		if errors.As(normalizeErr, &failure) {
			path = failure.Path
		}
		return ReadResult{}, sourceIncompleteError(valid, path, normalizeErr)
	}
	if err := r.ensureSameRun(run); err != nil {
		return ReadResult{}, err
	}
	return ReadResult{
		Capture: normalized,
		Source: buildSource(run, session.FormatTimestamp(started),
			session.FormatTimestamp(r.now()), buildCoverage(coverageInput{})),
	}, nil
}
