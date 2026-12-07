package config

import "errors"

// ErrInputFileTooLarge 是有界配置文件读取端口的共享超限信号。
// Session 定义和 profile 文件编辑在各自边界映射为 Rule/Value 限额错误，不回显底层 IO 文本。
var ErrInputFileTooLarge = errors.New("config: input file exceeds the limit")
