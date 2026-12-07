// Package text 定义 Rule/Value 正文的字节级规范。
//
// 它只处理“文本怎样才算同一份 canonical 内容”以及 Whistle/Node 的空白判据；不做注释解析、
// token 化或引用展开——那些属于 managed renderer。把这些极易写错的语义集中在一处，是为了让
// 持久化、命令输入和渲染使用同一份规则。
package text

import "strings"

// NormalizeLineEndings 把 CRLF 与孤立 CR 统一成 LF。
//
// 它不 trim、不做 Unicode normalization，也不碰 LF 以外的空白：Rule/Value 正文里的行尾空格、
// Tab、首尾空行和 BOM 都属于用户内容。BOM（U+FEFF）不是换行，必须原样保留。
func NormalizeLineEndings(value string) string {
	if !strings.ContainsRune(value, '\r') {
		return value
	}
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

// IsWhitespace 复刻 ECMAScript 的 `\s`（Whistle 在 Node 里用 `split(/\s+/)` 和 `/^\s*$/`）。
//
// 不能用 Go 的 unicode.IsSpace：两者对 U+0085 与 U+FEFF 的判断相反。渲染时的分词必须与
// Whistle 实际看到的 token 一致，否则同一段正文会在两处被切成不同的 token。JS 的 `\s` 与
// `\S` 互补，因此同一个函数也用于 shorthand 判据里的“非空白”检查。
func IsWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ',
		'\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// IsBlank 判断字符串是否只由 ECMAScript 空白组成（允许空串）。
//
// Rule value 的合法性用它判断：空白集合包含 U+FEFF，不能直接使用 Go 的 unicode.IsSpace。
func IsBlank(value string) bool {
	for _, r := range value {
		if !IsWhitespace(r) {
			return false
		}
	}
	return true
}
