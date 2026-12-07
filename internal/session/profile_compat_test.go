package session

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"w2x/internal/config/origin"
)

func TestWP2SessionProfilesUpgradeInMemory(t *testing.T) {
	raw, err := os.ReadFile("testdata/session-running-from-wp2.json")
	if err != nil {
		t.Fatal(err)
	}
	state, err := DecodeState(raw)
	if err != nil {
		t.Fatal(err)
	}
	running := state.(*RunningState)
	if running.SchemaVersion != 4 || len(running.Profiles) != 0 || running.ActiveRound == nil {
		t.Fatalf("upgrade: %+v", running)
	}
	encoded, err := EncodeState(state)
	if err != nil || !bytes.Contains(encoded, []byte(`"schemaVersion":4`)) {
		t.Fatalf("encode %s %v", encoded, err)
	}
	// 文件保持原样，只有下次正常写入才发布新版。
	unchanged, err := os.ReadFile("testdata/session-running-from-wp2.json")
	if err != nil || !bytes.Equal(raw, unchanged) {
		t.Fatal("reader rewrote fixture")
	}
	for _, addition := range []string{`"profiles":[],`, `"profiles":null,`} {
		broken := strings.Replace(string(raw), `"schemaVersion": 2,`, `"schemaVersion": 2,`+addition, 1)
		if broken == string(raw) {
			broken = strings.Replace(string(raw), `"schemaVersion":2,`, `"schemaVersion":2,`+addition, 1)
		}
		if _, err := DecodeState([]byte(broken)); err == nil {
			t.Fatal("old version accepted profiles")
		}
	}
	for name, state := range fixtureAllStates() {
		t.Run(name, func(t *testing.T) {
			current, err := EncodeState(state)
			if err != nil {
				t.Fatal(err)
			}
			old := bytes.Replace(current, []byte(`"schemaVersion":4`), []byte(`"schemaVersion":2`), 1)
			upgraded, err := DecodeState(old)
			if err != nil {
				t.Fatal(err)
			}
			result, err := EncodeState(upgraded)
			if err != nil || !bytes.Equal(current, result) {
				t.Fatalf("variant changed: %v", err)
			}
		})
	}
}

func TestProfileStateValidationAndImmutability(t *testing.T) {
	state := fixtureRunningState()
	info := ProfileInfo{Level: "global", Name: "p", Layer: "profile", Path: "/tmp/profiles/p.json", Digest: fixtureDigest()}
	state.Profiles = []ProfileInfo{info}
	encoded, err := EncodeState(state)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeState(encoded)
	if err != nil || restored.Identity().Profiles[0] != info {
		t.Fatalf("roundtrip %v", err)
	}
	next := *state
	next.Revision++
	next.Profiles = []ProfileInfo{info}
	next.Profiles[0].Digest = fixtureDigestAt(2)
	if err := ValidateTransition(state, &next); err == nil {
		t.Fatal("changed frozen profile identity")
	}
	for _, source := range []origin.Profile{{Level: "global", Name: "p", Layer: "project-default"}, {Level: "global", Name: "p", Layer: "unknown"}, {Level: "bad", Name: "p", Layer: "profile"}} {
		state.Profiles[0].Level = source.Level
		state.Profiles[0].Name = source.Name
		state.Profiles[0].Layer = source.Layer
		if _, err := EncodeState(state); err == nil {
			t.Fatalf("accepted %+v", source)
		}
	}
}
