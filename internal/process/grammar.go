package process

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// identityMaxBytes 是持久化 processStartId 的字节上限（契约固定 256）。
	identityMaxBytes = 256
	// platformOutputMaxBytes 是平台输出/平台数据文件的字节上限。
	platformOutputMaxBytes = 4096
)

var (
	// genericTokenPattern 是 reader 通用 grammar：<scheme>:<payload>，禁止空白与控制字符。
	genericTokenPattern = regexp.MustCompile(`^([a-z][a-z0-9-]{0,31}):([A-Za-z0-9._:-]+)$`)
	// linuxTokenPattern 是已写入 token 的精确 grammar；UUID 只接受 lowercase，整数禁止前导零。
	linuxTokenPattern = regexp.MustCompile(`^linux-proc-v1:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):(0|[1-9][0-9]*)$`)
	// darwinTokenPattern 同上，scheme 为 darwin-ps-v1。
	darwinTokenPattern = regexp.MustCompile(`^darwin-ps-v1:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):(0|[1-9][0-9]*)$`)
	// uuidPattern 用于平台输出的 boot 标识；大小写不敏感，解析后统一规范化为小写。
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// darwinLstartPattern 是 C locale 下 ps -o lstart= 的定宽输出：
	// 单行、英文星期/月份、日期最多两位且单位数日前有空格、年份后只允许水平 padding。
	darwinLstartPattern = regexp.MustCompile(`^(Sun|Mon|Tue|Wed|Thu|Fri|Sat) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) ( [1-9]|[12][0-9]|3[01]) ([01][0-9]|2[0-3]):([0-5][0-9]):([0-5][0-9]) ([0-9]{4})[ \t]*\n?$`)
)

// TokenStatus 是持久化 token 解析结果的封闭状态。
type TokenStatus string

const (
	// TokenKnown 表示 token 属于本版本已实现的 scheme 且符合精确 grammar。
	TokenKnown TokenStatus = "known"
	// TokenUnknownScheme 表示 token 语法合法但 scheme 不属于本版本。
	TokenUnknownScheme TokenStatus = "unknown-scheme"
	// TokenMalformed 表示 token 不满足长度/字符/精确 grammar。
	TokenMalformed TokenStatus = "malformed"
)

// ParseResult 是 processStartId 的解析结果。
type ParseResult struct {
	// Status 是封闭状态。
	Status TokenStatus
	// Scheme 是解析出的 scheme；malformed 且无法识别 scheme 时为空串。
	Scheme string
	// Token 只在 Status 为 known 时给出 canonical token。
	Token string
}

// ParseProcessStartID 解析持久化 token。
//
// 判定顺序固定：先长度与通用 grammar，再对两个已知 scheme 做更窄的精确匹配。已知 scheme 只要 UUID
// 大小写、字段数、分隔符或整数 canonical form 不匹配，就返回 malformed（调用方按 unknown 处理），
// 绝不能降级成“同 scheme 但不同”，否则损坏的旧证据会被解释成 PID 复用并授权回收。
func ParseProcessStartID(value string) ParseResult {
	if len(value) < 1 || len(value) > identityMaxBytes {
		return ParseResult{Status: TokenMalformed}
	}
	generic := genericTokenPattern.FindStringSubmatch(value)
	if generic == nil {
		return ParseResult{Status: TokenMalformed}
	}
	scheme := generic[1]
	switch scheme {
	case "linux-proc-v1":
		if linuxTokenPattern.MatchString(value) {
			return ParseResult{Status: TokenKnown, Scheme: scheme, Token: value}
		}
		return ParseResult{Status: TokenMalformed, Scheme: scheme}
	case "darwin-ps-v1":
		if darwinTokenPattern.MatchString(value) {
			return ParseResult{Status: TokenKnown, Scheme: scheme, Token: value}
		}
		return ParseResult{Status: TokenMalformed, Scheme: scheme}
	default:
		return ParseResult{Status: TokenUnknownScheme, Scheme: scheme}
	}
}

// asciiText 把平台输出转成 ASCII 文本；超长或含非 ASCII 字节都视为 malformed。
//
// 平台输出只含 ASCII 路径/时间；放宽到 UTF-8 会让 locale 相关的宽字符参与解析。
func asciiText(data []byte) (string, bool) {
	if len(data) > platformOutputMaxBytes {
		return "", false
	}
	for _, b := range data {
		if b > 0x7f {
			return "", false
		}
	}
	return string(data), true
}

// parseExactUUIDOutput 解析“恰好一个 UUID，最多一个结尾 LF”的平台输出。
//
// 多余换行、CRLF、前后空白和非 ASCII 都返回 false；成功后规范化为 lowercase。
func parseExactUUIDOutput(data []byte) (string, bool) {
	text, ok := asciiText(data)
	if !ok {
		return "", false
	}
	if strings.HasSuffix(text, "\n") {
		text = text[:len(text)-1]
	}
	if strings.Contains(text, "\n") || strings.Contains(text, "\r") || !uuidPattern.MatchString(text) {
		return "", false
	}
	return strings.ToLower(text), true
}

// parseLinuxProcStatStartTicks 从 /proc/<pid>/stat 提取第 22 字段 starttime。
//
// comm 字段可能包含空格和 `)`，所以必须从最后一个 `)` 之后再按空白切分；直接切整行会把带空格的
// 进程名算成多个字段，从而读到错误的启动时间。
func parseLinuxProcStatStartTicks(data []byte) (string, bool) {
	stat, ok := asciiText(data)
	if !ok {
		return "", false
	}
	closing := strings.LastIndex(stat, ")")
	if closing < 0 {
		return "", false
	}
	fields := strings.Fields(stat[closing+1:])
	// `)` 之后第一个字段是 state（总第 3 字段），因此 starttime（总第 22 字段）在下标 19。
	if len(fields) <= 19 {
		return "", false
	}
	return canonicalDecimal(fields[19])
}

// parseDarwinLstartEpochSeconds 显式解析 C locale 的 lstart 文本。
//
// 不使用 locale 相关的时间解析：先按固定英文月份/星期匹配，再做 calendar round-trip 与星期校验，
// 任何越界日期或月份/星期不一致都返回 false。返回值是无符号十进制 epoch 秒。
func parseDarwinLstartEpochSeconds(data []byte) (string, bool) {
	text, ok := asciiText(data)
	if !ok {
		return "", false
	}
	match := darwinLstartPattern.FindStringSubmatch(text)
	if match == nil {
		return "", false
	}
	weekdays := []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	months := []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	weekday := indexOf(weekdays, match[1])
	month := indexOf(months, match[2])
	// BSD ps 对单位数日期补空格（"Jul  1"），匹配后需要先去掉对齐空格。
	day, okDay := canonicalDecimal(strings.TrimSpace(match[3]))
	hour, okHour := canonicalDecimal(match[4])
	minute, okMinute := canonicalDecimal(match[5])
	second, okSecond := canonicalDecimal(match[6])
	year, okYear := canonicalDecimal(match[7])
	if weekday < 0 || month < 0 || !okDay || !okHour || !okMinute || !okSecond || !okYear {
		return "", false
	}
	dayValue := atoi(day)
	hourValue := atoi(hour)
	minuteValue := atoi(minute)
	secondValue := atoi(second)
	yearValue := atoi(year)
	parsed := time.Date(yearValue, time.Month(month+1), dayValue, hourValue, minuteValue, secondValue, 0, time.UTC)
	// time.Date 会把越界字段规范化，所以必须逐项 round-trip 校验。
	if parsed.Year() != yearValue || int(parsed.Month()) != month+1 || parsed.Day() != dayValue ||
		parsed.Hour() != hourValue || parsed.Minute() != minuteValue || parsed.Second() != secondValue ||
		int(parsed.Weekday()) != weekday || parsed.Unix() < 0 {
		return "", false
	}
	return strconv.FormatInt(parsed.Unix(), 10), true
}

// canonicalDecimal 校验纯十进制数字并去掉前导零。
//
// 用字符串处理而不是返回整数，避免 tick 计数经过浮点或窄整数后丢精度。
func canonicalDecimal(digits string) (string, bool) {
	if digits == "" {
		return "", false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	trimmed := strings.TrimLeft(digits, "0")
	if trimmed == "" {
		return "0", true
	}
	return trimmed, true
}

// atoi 把已校验的十进制字符串转成 int；调用方只在自己的长度范围内使用。
func atoi(digits string) int {
	value := 0
	for _, r := range digits {
		value = value*10 + int(r-'0')
	}
	return value
}

// indexOf 返回 needle 在列表中的下标，找不到返回 -1。
func indexOf(list []string, needle string) int {
	for index, candidate := range list {
		if candidate == needle {
			return index
		}
	}
	return -1
}

// ValidTokenSyntax 只校验通用 reader grammar（长度与 scheme:payload 字符集）。
//
// 锁 owner 等持久化结构用它判断“形状合法”，而“是否属于已知 scheme”留给 Compare 处理：形状合法但
// scheme 未知的 owner 必须继续被当成 live/busy 保护，不能因为不认识就被按 grace 回收。
func ValidTokenSyntax(value string) bool {
	if len(value) < 1 || len(value) > identityMaxBytes {
		return false
	}
	return genericTokenPattern.MatchString(value)
}
