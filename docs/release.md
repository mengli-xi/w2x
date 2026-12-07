# 公开发布

只发布 distribution 二进制，不发布开发专用构建。不改 Go 模块路径，不发布 npm 包。

## 1. 发版

1. 确认 main 已合入待发布提交，工作树干净；核对版本号尚未使用。
2. 在 main 上运行 `make check`，再按下文预演构建和安装。
3. 创建并推送版本 tag（下面的版本号仅为示例）：

   ```sh
   git tag v0.1.0
   git push origin v0.1.0
   ```

4. 等待 release workflow 完成。它在 Ubuntu 上先执行 `make check`，再构建四个平台，最后用 runner
   自带的 `gh release create` 上传全部产物并生成说明。只有 tag push 触发，权限只需 `contents: write`。
5. 检查 Release 的四个压缩包和 `checksums.txt`，下载校验并运行本机产物。tag `v0.1.0` 对应
   `w2x --version` 的 `0.1.0`，二进制版本不带 `v`。

## 2. 产物与校验

```text
dist/
  w2x_<version>_darwin_arm64.tar.gz
  w2x_<version>_darwin_amd64.tar.gz
  w2x_<version>_linux_arm64.tar.gz
  w2x_<version>_linux_amd64.tar.gz
  checksums.txt
```

每个包只有 `w2x`、`LICENSE`、`README.md`。tar 用 ustar，uid/gid 为 0，用户名/组名为空；
macOS 禁止 AppleDouble 元数据。GNU tar 使用 `--owner=0 --group=0 --numeric-owner`，bsdtar 使用
`--uid 0 --gid 0 --uname '' --gname ''`。gzip 不保存输入文件名与时间。

构建强制 `CGO_ENABLED=0`、清空 `GOFLAGS`，使用 `-trimpath` 去掉构建机路径，并通过 ldflags
注入 `w2x/internal/buildinfo.Version`，并加 `-s -w` 去掉符号表和 DWARF 调试信息，压缩包约小一半。
panic 栈依赖的函数表和 `go version -m` 读取的 build info 都保留；要用 delve 调试时，在同一个 tag 上
去掉 `-s -w` 重新构建。
每个交叉产物都经 `scripts/verify-flavor.sh` 校验，不能带 personal tag。

`checksums.txt` 使用 SHA-256 两空格文件名格式。在下载目录执行：

```sh
sha256sum -c checksums.txt
# macOS 也可用：
shasum -a 256 -c checksums.txt
```

只下载一个包时，先从校验文件中取出该文件名对应的一行，再交给校验工具；不要因为其他包缺失而忽略失败。
校验文件与产物来自同一 Release，不能替代独立签名验证。

## 3. 本地预演

需要已安装的 Go（版本见 go.mod）、tar、gzip，以及 sha256sum 或 shasum，不安装工具链或依赖。
构建版本接受 `X.Y.Z` 及 `X.Y.Z-rc.1` 这类预发布后缀，不带 `v`；非法参数退出 2。

```sh
make check
make release VERSION=0.0.0-test
# 或：DIST_DIR=/tmp/w2x-release sh scripts/release/build.sh 0.0.0-test
(cd dist && shasum -a 256 -c checksums.txt)
for archive in dist/*.tar.gz; do tar -tvf "$archive"; done
python3 scripts/release/test-build.py dist 0.0.0-test
```

`VERSION` 必填。默认输出 `dist/`，`DIST_DIR` 可覆盖；脚本先检查目录只含自己的压缩包和校验文件，
再清除旧产物。混有其他文件、目录或符号链接时拒绝执行，不递归删除输出目录。预演失败时不要上传部分产物，
修复后完整重跑。

解压本机对应的包，在临时目录运行 `w2x --version`。四个二进制都要用 `go version -m` 确认无 personal tag，
用 `strings` 检查没有 `/Users/` 等构建机绝对路径；交叉产物不能在本机运行，不以此替代目标平台运行验证。

### 安装器预演

`install.sh` 是 POSIX sh。全部执行逻辑位于 `main` 函数，只有文件末行调用它；管道下载中断时不执行半份安装。
识别 Darwin/Linux 与 arm64/amd64；版本接受有无 `v`，未设置时解析
GitHub Releases latest 页的重定向，不调用 API。`W2X_DOWNLOAD_BASE` 默认是
`https://github.com/mengli-xi/w2x/releases/download`，镜像须保留 `v<version>/<产物名>` 布局；它不改变 latest
查询地址。`W2X_INSTALL_DIR` 默认 `$HOME/.local/bin`。所有提示写 stderr。

安装先下载压缩包和校验文件，严格选择当前包唯一的一行 SHA-256，校验后只解压 `w2x`，
核对其 `--version`，再写同目录临时文件、chmod 0755、mv 原子替换。失败不覆盖旧二进制。
临时下载目录和未发布文件由 trap 清理。不使用 sudo、不改 shell；缺少校验工具直接失败。
下载使用有界超时和重试；curl 不在时使用 wget，sha256sum 不在时使用 shasum。

构建完成后运行：

```sh
sh -n install.sh scripts/release/build.sh
# 已安装 shellcheck 时也运行；不为测试下载工具：
shellcheck install.sh scripts/release/build.sh
python3 scripts/release/test-install.py dist 0.0.0-test
```

测试需要 Python 3、已有下载器和校验工具，以及可绑定 loopback 的环境。它在当前 Python 进程里起本地
HTTP 服务线程，结束时 shutdown、close、join，不创建常驻后台进程。每例都用临时 HOME、下载目录和安装目录，
不碰真实 `~/.local/bin` 或 w2x/Whistle 状态，也不访问 GitHub。不进入 `make check`。
覆盖正常安装、版本有无 `v`、原子替换、错误校验和不留文件/保留旧文件、校验条目缺失/重复、未知平台/架构、
非法版本、下载失败、下载器/校验工具缺失、wget/shasum 回退，以及用注入重定向结果验证 latest 解析。
另将半份脚本和缺少最后调用行的脚本从 stdin 交给 sh，确认没有下载、文件变更或 HTTP 请求。
没有可选回退工具的环境会明确 skip 对应用例，不安装它们。

## 4. 失败与重试

- 检查失败：不发布，修复 main 后重新验证。不要为 CI 放宽或跳过既有测试。
- 构建失败：不上传局部文件，完整重建并复查校验文件。
- 上传失败：先检查是否已创建 Release 或上传部分 assets；workflow 的 create 不会覆盖现有 Release。
- 尚未对外使用的误发版本：先核对 tag 指向，再删除远端 Release 和 tag、本地 tag，修复后重新创建并 push。
  删除 Release 不会自动删除 tag，删除 tag 也不会自动删除 Release。删除会使下载链接短暂或永久失效。
- 已有人使用的版本：不要移动 tag 或悄悄替换同名包，应发新版本并说明差异，保留旧校验结果的可追溯性。

这些远端操作由维护者显式执行；本地构建脚本不调用 GitHub、不打 tag、不 push。
