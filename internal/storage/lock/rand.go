package lock

import (
	"crypto/rand"
	"fmt"
)

// newUUIDv4 生成 lowercase UUID v4。
//
// ownerToken、operationId 与 quarantine token 都要求独立随机 UUID v4；用 crypto/rand 生成，
// 版本位与 variant 位按 RFC 4122 设置。
func newUUIDv4() (string, error) {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return "", err
	}
	buffer[6] = (buffer[6] & 0x0f) | 0x40
	buffer[8] = (buffer[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buffer[0:4], buffer[4:6], buffer[6:8], buffer[8:10], buffer[10:16]), nil
}
