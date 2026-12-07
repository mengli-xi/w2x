//go:build !darwin

package proc

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseProcessRows(t *testing.T) {
	rows, err := parseProcessRows([]byte("  4242     1\n  5000  4242\n"))
	if err != nil {
		t.Fatalf("parseProcessRows: %v", err)
	}
	expected := []ProcessRow{
		{PID: 4242, PPID: 1},
		{PID: 5000, PPID: 4242},
	}
	if !reflect.DeepEqual(rows, expected) {
		t.Fatalf("rows = %#v", rows)
	}
	for _, malformed := range []string{"abc 1\n", "1 abc\n", "0 1\n", "1\n"} {
		if _, err := parseProcessRows([]byte(malformed)); err == nil {
			t.Fatalf("malformed %q must fail", malformed)
		}
	}
}

func TestPSTopologyFailureIsTypedError(t *testing.T) {
	topology := PSTopology{Path: "/nonexistent/ps", Timeout: 50 * time.Millisecond}
	if _, err := topology.Snapshot(context.Background()); err == nil {
		t.Fatal("missing ps must be an error, not an empty snapshot")
	}
}

// TestPSTopologyBoundedWait 验证非 darwin 接线、原错误分类及未回收 ps 的防堆积。
func TestPSTopologyBoundedWait(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name, want := "timeout", "proc: process topology snapshot timed out"
		if cancelled {
			name, want = "cancel", "proc: process topology snapshot failed"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				child := newFakePS()
				child.tail = "\n"
				topology := &PSTopology{}
				starts := attachFakePS(t, &topology.execution, child, psArgsOptions())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan error, 1)
				startedAt := time.Now()
				go func() {
					rows, err := topology.Snapshot(ctx)
					if rows != nil {
						t.Error("unfinished output escaped")
					}
					result <- err
				}()
				synctest.Wait()
				if cancelled {
					cancel()
				}
				err := <-result
				budget := 2*time.Second + psKillGrace
				if cancelled {
					budget = psKillGrace
				}
				// 先记录断言，再回收假进程，确保失败路径也不遗留 goroutine。
				if err == nil || err.Error() != want || time.Since(startedAt) != budget {
					t.Errorf("Snapshot: %v after %v, want %q after %v", err, time.Since(startedAt), want, budget)
				}
				if _, err := topology.Snapshot(context.Background()); err == nil || err.Error() != "proc: process topology snapshot timed out" || *starts != 1 {
					t.Errorf("pending snapshot: starts=%d err=%v", *starts, err)
				}
				close(child.exit)
				<-topology.execution.pending
				next := newFakePS()
				next.tail = "\n"
				attachFakePS(t, &topology.execution, next, psArgsOptions())
				close(next.exit)
				rows, err := topology.Snapshot(context.Background())
				if err != nil || !reflect.DeepEqual(rows, []ProcessRow{{PID: 4242, PPID: 1}}) {
					t.Fatalf("normal snapshot: %v, %v", rows, err)
				}
			})
		})
	}
}
