package storage

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileLockResourceRoundtrip(t *testing.T) {
	p, err := NewPaths(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := ProfileLockResource(filepath.Join(p.Home(), "project", ".w2x", "profiles", "default.json"))
	second := ProfileLockResource(filepath.Join(p.Home(), "another", ".w2x", "profiles", "default.json"))
	if first.Equal(second) || len(first.Name) != 64 {
		t.Fatal("file paths did not determine distinct resources")
	}
	b, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip LockResource
	if err := json.Unmarshal(b, &roundtrip); err != nil || !first.Equal(roundtrip) {
		t.Fatalf("owner resource roundtrip: %+v %v", roundtrip, err)
	}
	path, err := p.LockDirectory(first)
	if err != nil {
		t.Fatal(err)
	}
	parsed, ok := ParseLockDirectoryName(filepath.Base(path))
	if !ok || !parsed.Equal(first) || !strings.HasPrefix(path, p.LocksRoot()+string(filepath.Separator)) {
		t.Fatalf("path roundtrip: %s %+v %t", path, parsed, ok)
	}
	for _, raw := range []string{`{"kind":"profile","name":"../x"}`, `{"kind":"profile","name":"` + first.Name + `","sessionId":""}`, `{"kind":"profile","name":""}`} {
		if err := json.Unmarshal([]byte(raw), &roundtrip); err == nil {
			t.Fatalf("accepted unsafe owner resource %s", raw)
		}
	}
}
