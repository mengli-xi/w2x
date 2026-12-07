//go:build !unix && benchmark

package checkpoint4

import (
	"context"
	"errors"
)

// Run 在非 Unix 平台直接拒绝：托管 Whistle 的 ownership proof 与进程采样依赖 Unix 进程表。
func Run(context.Context, Options) error {
	return errors.New("checkpoint4: the benchmark harness requires a Unix-like platform")
}
