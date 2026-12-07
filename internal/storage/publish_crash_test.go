package storage

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const crashDocument = "{\"schemaVersion\":1,\"body\":\"complete journal\"}\n"

// crashReader 让子进程在 temp 创建或半写后退出，不执行 defer 清理。
type crashReader struct {
	point string
	reads int
}

func (r *crashReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		if r.point == "temp-created" {
			os.Exit(71)
		}
		return copy(p, crashDocument[:10]), nil
	}
	if r.reads == 2 {
		if r.point == "half-written" {
			os.Exit(71)
		}
		return copy(p, crashDocument[10:]), nil
	}
	return 0, io.EOF
}

func TestAtomicPublishCrashHelper(t *testing.T) {
	point := os.Getenv("W2X_PUBLISH_CRASH")
	if point == "" {
		return
	}
	target := os.Getenv("W2X_PUBLISH_TARGET")
	err := atomicCreatePrivateFile(target, &crashReader{point: point}, func(dir string) error {
		if point == "after-rename" {
			os.Exit(71)
		}
		if err := SyncDirectory(dir); err != nil {
			return err
		}
		if point == "directory-synced" {
			os.Exit(71)
		}
		return nil
	}, func() error {
		if point == "file-synced" || point == "before-rename" {
			os.Exit(71)
		}
		return nil
	})
	t.Fatalf("helper unexpectedly returned: %v", err)
}

// TestAtomicPublishCrashCanonicalIsAbsentOrComplete 不依赖 sleep/采样竞态，直接在实际 writer 边界退出子进程。
func TestAtomicPublishCrashCanonicalIsAbsentOrComplete(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, point := range []string{"temp-created", "half-written", "file-synced", "before-rename", "after-rename", "directory-synced"} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "attachment.json")
			cmd := exec.Command(exe, "-test.run=^TestAtomicPublishCrashHelper$")
			cmd.Env = append(os.Environ(), "W2X_PUBLISH_CRASH="+point, "W2X_PUBLISH_TARGET="+target)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 71 {
				t.Fatalf("child: %v, %s", err, output)
			}
			data, err := ReadPrivateFileLimited(target, 1024)
			published := point == "after-rename" || point == "directory-synced"
			if published {
				if err != nil || !bytes.Equal(data, []byte(crashDocument)) {
					t.Fatalf("partial canonical %q, %v", data, err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unpublished canonical %q, %v", data, err)
			}
		})
	}
}
