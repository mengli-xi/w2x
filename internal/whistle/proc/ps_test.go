package proc

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

// fakePS 不响应 Kill；只有测试关闭 exit 才允许 Wait 完成。synctest 注入虚拟时钟，
// 所有 deadline/宽限都不消耗真实时间；每个测试结束前必须等待 execution.pending 关闭。
type fakePS struct {
	exit   chan struct{}
	killed chan struct{}
	stdout io.Writer
	tail   string
	err    error
}

func newFakePS() *fakePS {
	return &fakePS{exit: make(chan struct{}), killed: make(chan struct{}), tail: " 1024 0:00.12\n"}
}

func (p *fakePS) Wait() error {
	<-p.exit
	_, _ = p.stdout.Write([]byte(p.tail))
	return p.err
}

func (p *fakePS) Kill() error {
	close(p.killed)
	return nil
}

// attachFakePS 也检查真正交给执行端口的路径与参数，避免只测试未接线的等待工具。
func attachFakePS(t *testing.T, execution *psExecution, child *fakePS, args []string) *int {
	t.Helper()
	starts := 0
	execution.start = func(path string, gotArgs []string, stdout, stderr io.Writer) (psChild, error) {
		starts++
		if path != psPath || !reflect.DeepEqual(gotArgs, args) {
			t.Errorf("command = %q %q, want %q %q", path, gotArgs, psPath, args)
		}
		child.stdout = stdout
		_, _ = stdout.Write([]byte("4242 1"))
		return child, nil
	}
	return &starts
}

func TestPSSamplerBoundedWait(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name, want := "timeout", "proc: process stats snapshot timed out"
		if cancelled {
			name, want = "cancel", "proc: process stats snapshot failed"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				child := newFakePS()
				sampler := &PSSampler{}
				starts := attachFakePS(t, &sampler.execution, child, psStatsArgs())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan error, 1)
				startedAt := time.Now()
				go func() {
					rows, err := sampler.Sample(ctx)
					if rows != nil {
						t.Error("unfinished output must not escape")
					}
					result <- err
				}()
				synctest.Wait()
				if cancelled {
					cancel()
				}
				err := <-result
				// 即使断言失败也先放行假进程并等后台回收，不能把 goroutine 留到测试结束。
				defer func() {
					close(child.exit)
					<-sampler.execution.pending
				}()
				if err == nil || err.Error() != want {
					t.Fatalf("Sample error = %v, want %q", err, want)
				}
				budget := 2*time.Second + psKillGrace
				if cancelled {
					budget = psKillGrace
				}
				if elapsed := time.Since(startedAt); elapsed != budget {
					t.Fatalf("returned after %v, want %v", elapsed, budget)
				}
				select {
				case <-child.killed:
				default:
					t.Fatal("cancellation must send Kill")
				}
				// ps 仍卡着时反复调用（含并发调用）都直接返回原超时，不启动第二个进程。
				for range 10 {
					go func() {
						rows, err := sampler.Sample(context.Background())
						if rows != nil || err == nil || err.Error() != "proc: process stats snapshot timed out" {
							t.Errorf("pending Sample = %v, %v", rows, err)
						}
						result <- err
					}()
				}
				for range 10 {
					<-result
				}
				if *starts != 1 || time.Since(startedAt) != budget {
					t.Fatalf("pending ps started new work: starts=%d elapsed=%v", *starts, time.Since(startedAt))
				}
			})
		})
	}
}

func TestPSSamplerReapsWithinGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := newFakePS()
		sampler := &PSSampler{}
		attachFakePS(t, &sampler.execution, child, psStatsArgs())
		go func() {
			<-child.killed
			<-time.NewTimer(50 * time.Millisecond).C
			close(child.exit)
		}()
		startedAt := time.Now()
		rows, err := sampler.Sample(context.Background())
		<-sampler.execution.pending
		if rows != nil || err == nil || err.Error() != "proc: process stats snapshot timed out" {
			t.Fatalf("deadline must win even with exit 0 in grace: %v, %v", rows, err)
		}
		if elapsed := time.Since(startedAt); elapsed != 2*time.Second+50*time.Millisecond {
			t.Fatalf("waited beyond child exit: %v", elapsed)
		}
	})
}

func TestPSSamplerResumesAfterBackgroundReap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := newFakePS()
		sampler := &PSSampler{}
		attachFakePS(t, &sampler.execution, child, psStatsArgs())
		if _, err := sampler.Sample(context.Background()); err == nil {
			t.Error("stuck ps must time out")
		}
		close(child.exit)
		<-sampler.execution.pending
		// 回收后下一次成功采样应只解析自己的完整输出，不混入上次的半截或迟到数据。
		next := newFakePS()
		attachFakePS(t, &sampler.execution, next, psStatsArgs())
		close(next.exit)
		rows, err := sampler.Sample(context.Background())
		if err != nil || len(rows) != 1 || rows[0] != (ProcessRow{PID: 4242, PPID: 1, RSSBytes: 1024 * 1024, CPUTimeMs: 120}) {
			t.Fatalf("normal sample = %+v, %v", rows, err)
		}
		select {
		case <-next.killed:
			t.Fatal("successful ps must not be killed")
		default:
		}
	})
}

func TestPSSamplerExecutionFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sampler := &PSSampler{}
		starts := 0
		sampler.execution.start = func(string, []string, io.Writer, io.Writer) (psChild, error) {
			starts++
			return nil, errors.New("cannot start")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := sampler.Sample(ctx); err == nil || err.Error() != "proc: process stats snapshot failed" || starts != 0 {
			t.Fatalf("pre-cancelled: starts=%d err=%v", starts, err)
		}
		for range 2 {
			if _, err := sampler.Sample(context.Background()); err == nil || err.Error() != "proc: process stats snapshot failed" {
				t.Fatalf("start failure: %v", err)
			}
		}
		if starts != 2 {
			t.Fatalf("failed start must not leave pending work: starts=%d", starts)
		}
		child := newFakePS()
		child.err = errors.New("nonzero exit")
		attachFakePS(t, &sampler.execution, child, psStatsArgs())
		close(child.exit)
		if rows, err := sampler.Sample(context.Background()); rows != nil || err == nil || err.Error() != "proc: process stats snapshot failed" {
			t.Fatalf("exit failure: %v, %v", rows, err)
		}
	})
}
