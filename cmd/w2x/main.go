// Command w2x 是 CLI 入口：接信号、组装命令、交给 cli.Run，再用它的结果退出。这里不放业务逻辑。
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"w2x/internal/cli"
)

// cancelSignals 是取消当前命令的信号集合。
//
// SIGINT 覆盖 Ctrl-C，SIGTERM 覆盖脚本取消，SIGHUP 覆盖关闭终端。它们只取消 ctx，让命令
// 收尾为 CLI_COMMAND_CANCELLED、exit 1，避免直接退出丢失 failed end、临时源和锁的清理。
// nohup 会预先忽略 SIGHUP；Notify 会撤销忽略，因此已忽略时不能注册，保持后台任务存活。
func cancelSignals() []os.Signal {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

func main() {
	os.Exit(run(os.Args[1:], spec()))
}

// run 是 main 的可测入口：接管信号、把命令交给 cli.Run，并返回进程退出码。
//
// 抽成函数是为了让测试用真实的信号路径跑一条会阻塞的观察命令：测试在子进程里调用它，再由父进程
// 发取消信号，不必给测试进程自己发信号而影响其他用例。
func run(argv []string, spec cli.Spec) int {
	// 接管 SIGPIPE：不接管的话，往已关闭的 stdout 写会直接杀掉进程，输出失败就拿不到退出码 1。
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	ctx, stop := signal.NotifyContext(context.Background(), cancelSignals()...)
	code := cli.Run(ctx, cli.Env{
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		LookupEnv: os.LookupEnv,
	}, argv, spec)
	stop()
	return code
}
