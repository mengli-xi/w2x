package text

import (
	"strings"
	"testing"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
)

// sampleCapture 返回一条字段齐全的 capture，供 text 渲染快照使用。
func sampleCapture() capture.Capture {
	body := []byte(`{"ok":true}`)
	total := len(body)
	endedAt := "2026-07-14T00:00:00.100Z"
	return capture.Capture{
		TrafficID: "traffic-1",
		URL:       strPtr("https://api.example.test/v1/orders"),
		Domain:    strPtr("api.example.test"),
		ClientIP:  strPtr("203.0.113.8"),
		Method:    strPtr("POST"),
		Status:    intPtr(201),
		StartedAt: "2026-07-14T00:00:00.000Z",
		EndedAt:   &endedAt,
		State:     capture.StateComplete,
		Request: capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}},
			Body:    capture.Body{State: capture.BodyAbsent},
		},
		Response: &capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}},
			Body: capture.Body{
				State:       capture.BodyAvailable,
				Payload:     &capture.BodyPayload{Bytes: body, UTF8: true},
				StoredBytes: len(body),
				TotalBytes:  &total,
			},
			ContentType: strPtr("application/json"),
		},
		MatchedRules: []capture.MatchedRule{{
			Operator: "host",
			Scope:    capture.ScopeRecord,
			Pattern:  strPtr("api.example.test"),
			Raw:      strPtr("api.example.test host://127.0.0.1"),
		}},
		Completeness: capture.FreezeCompleteness(true, nil),
	}
}

func strPtr(value string) *string { return &value }
func intPtr(value int) *int       { return &value }

// TestSelectedRendersFieldBlocks 固定 text 投影块的形状与字段顺序。
func TestSelectedRendersFieldBlocks(t *testing.T) {
	selected := projection.Project(sampleCapture(), []projection.Field{
		projection.FieldSummary,
		projection.FieldResBody,
		projection.FieldRules,
	})
	want := `summary:
{
  "method": "POST",
  "url": "https://api.example.test/v1/orders",
  "status": 201,
  "clientIp": "203.0.113.8",
  "startedAt": "2026-07-14T00:00:00.000Z",
  "endedAt": "2026-07-14T00:00:00.100Z",
  "durationMs": 100
}
response:
{
  "body": {
    "state": "available",
    "encoding": "utf8",
    "data": "{\"ok\":true}",
    "contentType": "application/json",
    "storedBytes": 11,
    "totalBytes": 11
  }
}
matchedRules:
[
  {
    "operator": "host",
    "scope": "record",
    "pattern": "api.example.test",
    "raw": "api.example.test host://127.0.0.1"
  }
]`
	got := strings.Join(Selected(selected), "\n")
	if got != want {
		t.Fatalf("Selected() =\n%s\nwant\n%s", got, want)
	}
}

// TestSelectedRendersNothingForEmptySelection 覆盖空选择不产生块。
func TestSelectedRendersNothingForEmptySelection(t *testing.T) {
	if lines := Selected(projection.Selected{}); len(lines) != 0 {
		t.Fatalf("lines = %v", lines)
	}
}

// TestSelectedRendersRequestAndHeaders 覆盖 request headers 与 trailers 的渲染。
func TestSelectedRendersRequestAndHeaders(t *testing.T) {
	source := sampleCapture()
	source.Request.Headers = capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
		{Name: "accept", OriginalName: "Accept", Value: "application/json"},
	}}
	selected := projection.Project(source, []projection.Field{projection.FieldReqHeaders})
	lines := Selected(selected)
	if len(lines) != 1 {
		t.Fatalf("lines = %v", lines)
	}
	if !strings.HasPrefix(lines[0], "request:\n{\n  \"headers\": {\n    \"headers\": {\n      \"state\": \"available\",") {
		t.Fatalf("block = %s", lines[0])
	}
	if !strings.Contains(lines[0], "\"entries\": [\n        {\n          \"name\": \"accept\",") {
		t.Fatalf("block = %s", lines[0])
	}
	if !strings.Contains(lines[0], "\"trailers\": {") {
		t.Fatalf("trailers missing from block = %s", lines[0])
	}
}

// TestMetadataIssuesRendersCompactJSON 覆盖 metadata 归因行。
func TestMetadataIssuesRendersCompactJSON(t *testing.T) {
	lines := MetadataIssues([]capture.MetadataIssue{
		{Field: capture.IssueFieldURL, Reason: capture.IssueSizeLimit},
		{Field: capture.IssueFieldStatusCode, Reason: capture.IssueInvalidValue},
	})
	if len(lines) != 1 {
		t.Fatalf("lines = %v", lines)
	}
	want := `Metadata issues: [{"field":"url","reason":"size-limit"},{"field":"res.statusCode","reason":"invalid-value"}]`
	if lines[0] != want {
		t.Fatalf("line = %q, want %q", lines[0], want)
	}
	if lines := MetadataIssues(nil); lines != nil {
		t.Fatalf("MetadataIssues(nil) = %v", lines)
	}
}

// TestSelectedDoesNotEscapeHTML 覆盖与 JSON 输出一致的转义策略。
func TestSelectedDoesNotEscapeHTML(t *testing.T) {
	source := sampleCapture()
	source.URL = strPtr("https://api.example.test/?q=a&b=<c>")
	selected := projection.Project(source, []projection.Field{projection.FieldURL})
	lines := Selected(selected)
	if len(lines) != 1 || !strings.Contains(lines[0], `"https://api.example.test/?q=a&b=<c>"`) {
		t.Fatalf("block = %v", lines)
	}
}
