//go:build integration

package install_test

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
)

// TestInstallRealWhistle 在临时 HOME 与临时 npm cache 下真实跑一次 npm ci。
//
// 它验证的是真实依赖树：内嵌 package-lock.json 能否被 npm ci 接受、装出来的 whistle/starting 版本是否
// 与支持矩阵一致、重复执行是否幂等。需要本机 PATH 上有 node/npm 并能访问 npm registry（默认公共 registry
// 或本机 npm 配置的镜像）；条件不满足时跳过而不是伪造成功。
func TestInstallRealWhistle(t *testing.T) {
	for _, name := range []string{"node", "npm"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s not on PATH", name)
		}
	}
	// HOME/npm cache 都换到临时目录：既不读用户 ~/.npmrc，也不写用户 npm cache，更不碰用户已有的
	// ~/.w2x、~/.WhistleAppData 或全局 w2。
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("npm_config_cache", t.TempDir())
	t.Setenv("WHISTLE_PATH", filepath.Join(home, "shared-whistle-data"))
	deps := install.DefaultDeps()

	started := time.Now()
	first, err := install.Install(context.Background(), deps)
	if err != nil {
		var pe *protocol.Error
		if errors.As(err, &pe) {
			t.Fatalf("first install: %v details=%v", err, pe.Details)
		}
		t.Fatalf("first install: %v", err)
	}
	t.Logf("first npm ci: changed=%t version=%s path=%s took=%s",
		first.Changed, first.Version, first.Path, time.Since(started))
	if !first.Changed {
		t.Fatal("first install must report changed=true")
	}
	if first.Version != "2.10.9" {
		t.Fatalf("version = %s", first.Version)
	}
	if !strings.HasPrefix(first.Path, home) {
		t.Fatalf("installation must live under the temporary HOME: %s", first.Path)
	}

	installation, err := install.Resolve(context.Background(), deps)
	if err != nil {
		t.Fatalf("resolve after install: %v", err)
	}
	t.Logf("resolved: version=%s starting=%s source=%s packageRoot=%s node=%s (%s) dataBase=%s",
		installation.Version, installation.StartingVersion, installation.Source, installation.PackageRoot,
		installation.NodeVersion, installation.NodeExecutable, installation.WhistleDataBase)
	if installation.Source != install.SourceManaged {
		t.Fatalf("source = %s, want managed", installation.Source)
	}
	if installation.Version != "2.10.9" || installation.StartingVersion != "8.0.3" {
		t.Fatalf("version/starting = %s/%s", installation.Version, installation.StartingVersion)
	}
	if installation.WhistleDataBase != filepath.Join(home, "shared-whistle-data") {
		t.Fatalf("dataBase = %s (WHISTLE_PATH must be honoured)", installation.WhistleDataBase)
	}
	if installation.NodeVersion == "" || installation.NodeExecutable == "" {
		t.Fatalf("node facts are incomplete: %+v", installation)
	}

	// 第二次必须什么都不做，且明显快于真实安装。
	started = time.Now()
	second, err := install.Install(context.Background(), deps)
	if err != nil {
		t.Fatalf("second install: %v", err)
	}
	t.Logf("second install: changed=%t path=%s took=%s", second.Changed, second.Path, time.Since(started))
	if second.Changed {
		t.Fatal("second install must be a no-op")
	}
	if second.Path != first.Path {
		t.Fatalf("path changed between runs: %s → %s", first.Path, second.Path)
	}
}
