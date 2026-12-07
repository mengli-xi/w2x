//go:build !personal

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/protocol"
)

// TestDistributionSkillErrorsMatchMissing 断言 distribution 读 personal 专属文档与读不存在文档的错误一致。
//
// 覆盖层字节没有编进 distribution，所以 references/feedback.md 只是“嵌入清单里没有的路径”：
// 不能出现任何“这是个人版文档”之类的特殊提示，否则等于向分发产物泄漏 personal 能力。
func TestDistributionSkillErrorsMatchMissing(t *testing.T) {
	personalOut, personalErr, personalCode := runSpecCLI(t,
		"skills", "get", "--file", "references/feedback.md")
	missingOut, missingErr, missingCode := runSpecCLI(t,
		"skills", "get", "--file", "references/not-bundled.md")

	if personalCode != protocol.ExitFailure || missingCode != protocol.ExitFailure {
		t.Fatalf("codes: personal=%d missing=%d", personalCode, missingCode)
	}
	if personalOut != missingOut {
		t.Fatalf("stdout differs: personal=%q missing=%q", personalOut, missingOut)
	}
	if got, want := normalizedSkillReadError(t, personalErr), normalizedSkillReadError(t, missingErr); got != want {
		t.Fatalf("error differs beyond the echoed request path:\n personal: %s\n  missing: %s", got, want)
	}
	// 去掉被回显的请求路径后再查：错误本身不能带 personal 相关的特殊措辞。请求路径必然含
	// "feedback"，它只是调用方自己给的字符串，不算泄漏。
	normalized := normalizedSkillReadError(t, personalErr)
	for _, forbidden := range []string{"personal", "Personal", "feedback", overlayProbeMarker} {
		if strings.Contains(normalized, forbidden) {
			t.Fatalf("distribution error mentions %q: %s", forbidden, normalized)
		}
	}
}

// TestDistributionBinaryOmitsPersonalSkillOverlay 在临时目录编译 distribution 产物并做字节搜索。
//
// `go version -m` 只看 build tag，证明不了“个人覆盖层的字节不在产物里”；这里直接编出二进制，
// 搜索 personal 占位文件里的唯一标记串，并要求产物自己读 personal 文档时给出与缺失文档相同的错误。
// 构建使用不带 -tags 的干净环境（cleanGoEnv 清掉 GOFLAGS），因此编出来的就是 distribution。
func TestDistributionBinaryOmitsPersonalSkillOverlay(t *testing.T) {
	root, _ := moduleRoot(t)
	binary := filepath.Join(t.TempDir(), "w2x")
	build := exec.Command(goTool(t), "build", "-o", binary, "./cmd/w2x")
	build.Dir = root
	build.Env = cleanGoEnv()
	var buildStderr bytes.Buffer
	build.Stderr = &buildStderr
	if err := build.Run(); err != nil {
		t.Fatalf("go build ./cmd/w2x: %v: %s", err, buildStderr.String())
	}
	content, err := os.ReadFile(binary)
	if err != nil {
		t.Fatalf("read built binary: %v", err)
	}
	for _, marker := range []string{overlayProbeMarker, "w2x-personal-skill-overlay-marker", "## 反馈（个人版）"} {
		if bytes.Contains(content, []byte(marker)) {
			t.Errorf("distribution binary contains the personal overlay marker %q", marker)
		}
	}
	// 产物自己的错误路径：读 personal 文档必须与读不存在文档一致（与上面 in-process 的断言同一份
	// 语义，但这里的证据来自真正分发出去的那个二进制）。
	feedbackOut, feedbackErr := runBuiltBinary(t, binary, "skills", "get", "--file", "references/feedback.md")
	missingOut, missingErr := runBuiltBinary(t, binary, "skills", "get", "--file", "references/not-bundled.md")
	if feedbackOut != missingOut {
		t.Fatalf("stdout differs: personal=%q missing=%q", feedbackOut, missingOut)
	}
	if got, want := normalizedSkillReadError(t, feedbackErr), normalizedSkillReadError(t, missingErr); got != want {
		t.Fatalf("built binary error differs beyond the echoed request path:\n personal: %s\n  missing: %s", got, want)
	}
}

// runBuiltBinary 执行编译好的产物，返回 stdout 与 stderr。
//
// HOME 指向临时目录：即使被测命令将来读了状态根，也不会碰到用户真实数据。
func runBuiltBinary(t *testing.T, binary string, args ...string) (string, string) {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		return stdout.String(), stderr.String()
	} else if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == protocol.ExitFailure {
		return stdout.String(), stderr.String()
	} else {
		t.Fatalf("%s %v: %v: %s", binary, args, err, stderr.String())
	}
	return "", ""
}

// normalizedSkillReadError 把错误里的 details.file 换成固定占位符后序列化。
//
// details.file 回显的是本次请求的相对路径（契约要求），因此“读个人文档”与
// “读任意不存在文档”的差别只允许是这一个被回显的请求值；category、code、message、reasonCode
// 必须逐字相同。否则就等于给了 personal 文档一条特殊错误，分发产物会因此暴露个人能力。
func normalizedSkillReadError(t *testing.T, stderr string) string {
	t.Helper()
	var envelope struct {
		Error *protocol.Error `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("decode error output %q: %v", stderr, err)
	}
	if envelope.Error == nil {
		t.Fatalf("error output has no error object: %q", stderr)
	}
	if envelope.Error.Code != "SKILL_READ_FAILED" || envelope.Error.Category != protocol.CategoryOperational {
		t.Fatalf("unexpected skill error: %+v", envelope.Error)
	}
	if envelope.Error.Details["reasonCode"] != "ENOENT" {
		t.Fatalf("reasonCode = %v, want ENOENT", envelope.Error.Details["reasonCode"])
	}
	envelope.Error.Details["file"] = "<requested>"
	encoded, err := json.Marshal(envelope.Error)
	if err != nil {
		t.Fatalf("encode error object: %v", err)
	}
	return string(encoded)
}
