package filter

import "strings"

// parseExactValues 在输入边界把 method/status 列表解析成已校验、小写的项。
// 引号只负责 DSL 分词，不放宽字段文法；正则不经过此入口（ADR 0021 R48）。
func parseExactValues(field Field, value string) ([]string, error) {
	items := strings.Split(value, ",")
	for i, item := range items {
		valid := validMethodToken(item)
		if field == FieldStatus {
			valid = validStatusCode(item) || (len(item) == 3 && item[0] >= '1' && item[0] <= '9' && strings.EqualFold(item[1:], "xx"))
		}
		if !valid {
			return nil, exactSyntaxError(field, value)
		}
		items[i] = strings.ToLower(item)
	}
	return items, nil
}

// validMethodToken 按 RFC 9110 tchar 校验非空 ASCII token，不接受 Unicode 折叠出的伪 method。
func validMethodToken(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !isASCIILetter(c) && !isASCIIDigit(c) && !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return true
}

// validStatusCode 只接受三位数字且首位非零，禁止 sentinel 或其内嵌数字命中 Nxx。
func validStatusCode(value string) bool {
	return len(value) == 3 && value[0] >= '1' && value[0] <= '9' && isASCIIDigit(value[1]) && isASCIIDigit(value[2])
}

// matchExact 供 search/wait 的求值及隧道识别共用；items 已由解析器校验并折叠。
func matchExact(field Field, items []string, value string) bool {
	if field == FieldStatus {
		if !validStatusCode(value) {
			return false
		}
	} else if !validMethodToken(value) {
		return false
	}
	lowered := strings.ToLower(value)
	for _, item := range items {
		if lowered == item || (field == FieldStatus && item[1:] == "xx" && item[0] == value[0]) {
			return true
		}
	}
	return false
}
