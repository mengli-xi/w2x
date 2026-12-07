package plan

import "fmt"

// uriComponentExtra 是 JavaScript encodeURIComponent 不转义的 ASCII 标点集合。
//
// Go 标准库没有等价函数：url.QueryEscape 会把空格写成 `+`，url.PathEscape 保留的字符集也不同。
// Starting 8.0.3 用 encodeURIComponent 生成 metadata 文件名和 expectedMain 后缀，差一个字节都会
// 让所有权证明找错文件或拒绝自己的实例，所以这里按 ECMAScript 规则逐字节实现。
const uriComponentExtra = "-_.!~*'()"

// EncodeURIComponent 等价于 JavaScript 的 encodeURIComponent。
//
// 输入按 UTF-8 字节编码，保留 A-Z a-z 0-9 与 `-_.!~*'()`，其余字节写成大写 %XX。
// 本包的 storage/config 标识都是 ASCII，但仍按字节实现，避免未来非 ASCII 输入得到与 Whistle
// 不同的路径。
func EncodeURIComponent(value string) string {
	needsEscape := false
	for index := 0; index < len(value); index++ {
		if !uriComponentByteSafe(value[index]) {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return value
	}
	encoded := make([]byte, 0, len(value)*3)
	for index := 0; index < len(value); index++ {
		current := value[index]
		if uriComponentByteSafe(current) {
			encoded = append(encoded, current)
			continue
		}
		encoded = append(encoded, fmt.Sprintf("%%%02X", current)...)
	}
	return string(encoded)
}

// uriComponentByteSafe 判断单个字节是否属于 encodeURIComponent 的 unescaped 集合。
func uriComponentByteSafe(value byte) bool {
	switch {
	case value >= 'A' && value <= 'Z':
		return true
	case value >= 'a' && value <= 'z':
		return true
	case value >= '0' && value <= '9':
		return true
	}
	for index := 0; index < len(uriComponentExtra); index++ {
		if value == uriComponentExtra[index] {
			return true
		}
	}
	return false
}
