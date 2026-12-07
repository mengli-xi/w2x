package session

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/config/values"
)

func TestCreationSnapshotStrictContentAndShape(t *testing.T) {
	source := origin.Profile{Level: "global", Name: "p", Layer: "profile"}
	rs, err := rules.NewSet([]rules.Rule{{Name: "global.p.r", Value: "* statusCode://418", Priority: 500, Sequence: 1, Origin: source}})
	if err != nil {
		t.Fatal(err)
	}
	vs, err := values.NewSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	// 已知规范文件字节固定来源摘要，不通过待测 snapshot 编码器生成期望。
	profileDigest := values.Digest(`{"schemaVersion":1,"rules":[{"name":"r","value":"* statusCode://418","priority":500}],"values":{}}`)
	snapshot := CreationSnapshot{SchemaVersion: 1, SessionID: fixtureSessionID, OperationID: fixtureOperationID, Name: "snapshot", InputDigest: fixtureDigest(), Profiles: ProfileSelection{Selectors: []string{"global/p"}, Profiles: []ProfileInfo{{Level: "global", Name: "p", Layer: "profile", Path: filepath.Join(t.TempDir(), "p.json"), Digest: profileDigest}}}, Rules: rs, Values: vs}
	document, ref, err := EncodeCreationSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeCreationSnapshot(document)
	if err != nil || restored.Rules.Rules[0] != rs.Rules[0] || !ValidDigest(ref.Digest) {
		t.Fatalf("roundtrip %+v %v", restored, err)
	}
	for _, broken := range [][]byte{
		bytes.Replace(document, []byte(`"schemaVersion":1`), []byte(`"schemaVersion":2`), 1),
		bytes.Replace(document, []byte(`"schemaVersion":1`), []byte(`"schemaVersion":1,"unknown":true`), 1),
		bytes.Replace(document, []byte(`"sequence":1`), []byte(`"sequence":null`), 1),
		bytes.Replace(document, []byte(`"values":[]`), []byte(`"values":null`), 1),
		bytes.Replace(document, []byte(`* statusCode://418`), []byte(`* statusCode://503`), 1),
		append(document, []byte("{}")...),
	} {
		if bytes.Equal(broken, document) {
			t.Fatal("test replacement did not match")
		}
		if _, err := DecodeCreationSnapshot(broken); err == nil {
			t.Fatalf("accepted invalid snapshot: %s", broken)
		}
	}
	snapshot.Profiles.Profiles[0].Digest = strings.Repeat("0", 64)
	if _, _, err := EncodeCreationSnapshot(snapshot); err == nil {
		t.Fatal("accepted mismatching source digest")
	}
}
