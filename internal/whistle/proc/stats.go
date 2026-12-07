package proc

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// PSSampler 用 `/bin/ps` 采集带内存与累计 CPU 时间的进程表 snapshot。
//
// 它与所有权证明用的 Topology 分开：停止证明只需要 PID/PPID 树，darwin 已用 sysctl 读取；
// 运行期性能统计（`session stats`）仍需 ps 的 rss/time，完全不需要命令行文本。
// 非 darwin 的 ps topology 与本采样器共用有界输出、取消和限时回收策略。
//
// 它只读进程表：只会终止本次 ps，不 signal 被采样的进程、不判断所有权，也不把缺失的 root 当成“没有进程”。
// 首次使用后不可复制；同一实例上未回收的 ps 会使后续调用直接返回采样超时。
type PSSampler struct {
	// Path 默认 /bin/ps。
	Path string
	// Timeout 是单次 ps 的上限，默认 2s。
	Timeout time.Duration
	// execution 与实例一起复用，未回收的 ps 会阻止后续采样；首次使用后不可复制。
	execution psExecution
}

// Sample 执行一次 ps 并解析 pid/ppid/rss/time。
//
// 输出为空是合法 snapshot（受限环境）；非零退出、超时、超限或字段不合法都返回 error，调用方不得
// 把 error 当成“进程数为 0”。
func (s *PSSampler) Sample(ctx context.Context) ([]ProcessRow, error) {
	path := s.Path
	if path == "" {
		path = psPath
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := s.execution.run(commandCtx, path, psStatsArgs())
	if errors.Is(commandCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("proc: process stats snapshot timed out")
	}
	if err != nil {
		return nil, errors.New("proc: process stats snapshot failed")
	}
	return parseProcessStatRows(output)
}

// psStatsArgs 返回性能统计用的 ps 参数。
//
// 列顺序固定：pid、ppid、rss（KiB）、time（累计 CPU 文本）。不取 command：调用方不需要它，省下的
// 列宽也让有界输出更难被截断。
func psStatsArgs() []string { return []string{"-axo", "pid=,ppid=,rss=,time="} }

// parseProcessStatRows 解析 `pid ppid rss time` 四列输出。
//
// 非法行返回 error 而不是被静默跳过：跳过会让进程数悄悄变小。
func parseProcessStatRows(data []byte) ([]ProcessRow, error) {
	text := string(data)
	rows := make([]ProcessRow, 0, 128)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 4 {
			return nil, errors.New("proc: process stats row is malformed")
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return nil, errors.New("proc: process stats pid is malformed")
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid < 0 {
			return nil, errors.New("proc: process stats ppid is malformed")
		}
		rssKiB, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || rssKiB < 0 {
			return nil, errors.New("proc: process stats rss is malformed")
		}
		cpuMs, err := parsePSTimeMs(fields[3])
		if err != nil {
			return nil, err
		}
		rows = append(rows, ProcessRow{PID: pid, PPID: ppid, RSSBytes: rssKiB * 1024, CPUTimeMs: cpuMs})
	}
	return rows, nil
}

// parsePSTimeMs 解析 ps 的累计 CPU 时间文本。
//
// darwin 与 linux 都用 `[[dd-]hh:]mm:ss[.fraction]` 形状：段数一到三段，可选 `dd-` 天数前缀，可选
// 小数秒。这里按段数解释而不是按固定宽度解析：BSD ps 省略前导 0 的时/分，procps 会补零，两者都是
// 同一格式的合法写法。
func parsePSTimeMs(value string) (int64, error) {
	malformed := errors.New("proc: process stats cpu time is malformed")
	rest := value
	days := int64(0)
	if index := strings.IndexByte(rest, '-'); index >= 0 {
		parsed, err := strconv.ParseInt(rest[:index], 10, 64)
		if err != nil || parsed < 0 {
			return 0, malformed
		}
		days = parsed
		rest = rest[index+1:]
	}
	fraction := int64(0)
	if index := strings.IndexByte(rest, '.'); index >= 0 {
		digits := rest[index+1:]
		if digits == "" {
			return 0, malformed
		}
		for index := 0; index < len(digits); index++ {
			if digits[index] < '0' || digits[index] > '9' {
				return 0, malformed
			}
		}
		// 小数秒按毫秒截断：ps 一般输出两位，多出来的位不影响毫秒级统计。
		padded := (digits + "000")[:3]
		parsed, err := strconv.ParseInt(padded, 10, 64)
		if err != nil {
			return 0, malformed
		}
		fraction = parsed
		rest = rest[:index]
	}
	segments := strings.Split(rest, ":")
	if len(segments) > 3 {
		return 0, malformed
	}
	units := []int64{1, 60, 3600}
	total := days * 24 * 3600
	for index, segment := range segments {
		if segment == "" {
			return 0, malformed
		}
		parsed, err := strconv.ParseInt(segment, 10, 64)
		if err != nil || parsed < 0 {
			return 0, malformed
		}
		// 段数决定单位：`mm:ss` 是最长见形态，`hh:mm:ss` 多一段，单独一段时按秒解释。
		total += parsed * units[len(segments)-1-index]
	}
	return total*1000 + fraction, nil
}
