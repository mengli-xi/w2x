package process

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

// fakeReadFile 用内存内容模拟 /proc，测试不依赖本机是否真的存在该 PID。
func fakeReadFile(files map[string][]byte, failures map[string]error) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		if err, ok := failures[path]; ok {
			return nil, err
		}
		data, ok := files[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return data, nil
	}
}

func TestLinuxObserveLive(t *testing.T) {
	readFile := fakeReadFile(map[string][]byte{
		"/proc/sys/kernel/random/boot_id": []byte(testBootID + "\n"),
		"/proc/4242/stat":                 []byte(linuxStatLine(4242, "node", "4", "987654")),
	}, nil)
	observation := New(Options{Platform: "linux", ReadFile: readFile}).Observe(4242)
	if observation.Status != StatusLive {
		t.Fatalf("observation = %+v", observation)
	}
	if observation.ProcessStartID != "linux-proc-v1:"+testBootID+":987654" {
		t.Fatalf("token = %q", observation.ProcessStartID)
	}
	if observation.Precision != PrecisionTick {
		t.Fatalf("precision = %q", observation.Precision)
	}
}

func TestLinuxObserveCommWithSpacesAndParens(t *testing.T) {
	readFile := fakeReadFile(map[string][]byte{
		"/proc/sys/kernel/random/boot_id": []byte(testBootID + "\n"),
		"/proc/4242/stat":                 []byte(linuxStatLine(4242, "w2 (proxy) worker", "4", "42")),
	}, nil)
	observation := New(Options{Platform: "linux", ReadFile: readFile}).Observe(4242)
	if observation.Status != StatusLive || observation.ProcessStartID != "linux-proc-v1:"+testBootID+":42" {
		t.Fatalf("observation = %+v", observation)
	}
}

func TestLinuxObserveFailures(t *testing.T) {
	bootPath := "/proc/sys/kernel/random/boot_id"
	statPath := "/proc/4242/stat"
	tests := []struct {
		name   string
		files  map[string][]byte
		fails  map[string]error
		status ObservationStatus
		reason UnknownReason
	}{
		{
			name:   "missing stat is missing",
			files:  map[string][]byte{bootPath: []byte(testBootID + "\n")},
			status: StatusMissing,
		},
		{
			name:   "missing boot id is unknown",
			files:  map[string][]byte{statPath: []byte(linuxStatLine(4242, "node", "4", "1"))},
			status: StatusUnknown,
			reason: ReasonIOFailed,
		},
		{
			name: "permission denied boot id",
			fails: map[string]error{
				bootPath: syscall.EACCES,
				statPath: nil,
			},
			files:  map[string][]byte{statPath: []byte(linuxStatLine(4242, "node", "4", "1"))},
			status: StatusUnknown,
			reason: ReasonPermissionDenied,
		},
		{
			name: "malformed stat",
			files: map[string][]byte{
				bootPath: []byte(testBootID + "\n"),
				statPath: []byte("4242 (node) S 1 2"),
			},
			status: StatusUnknown,
			reason: ReasonMalformedPlatformData,
		},
		{
			name: "malformed boot id",
			files: map[string][]byte{
				bootPath: []byte("not-a-uuid\n"),
				statPath: []byte(linuxStatLine(4242, "node", "4", "1")),
			},
			status: StatusUnknown,
			reason: ReasonMalformedPlatformData,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			failures := test.fails
			if failures == nil {
				failures = map[string]error{}
			}
			observation := New(Options{Platform: "linux", ReadFile: fakeReadFile(test.files, failures)}).Observe(4242)
			if observation.Status != test.status || observation.Reason != test.reason {
				t.Fatalf("observation = %+v, want status %q reason %q", observation, test.status, test.reason)
			}
		})
	}
}

func TestLinuxObserveUnknownIOError(t *testing.T) {
	observation := New(Options{Platform: "linux", ReadFile: func(string) ([]byte, error) {
		return nil, errors.New("boom")
	}}).Observe(4242)
	if observation.Status != StatusUnknown || observation.Reason != ReasonIOFailed {
		t.Fatalf("observation = %+v", observation)
	}
}
