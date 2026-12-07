#!/bin/sh
# 下载并校验公开二进制；只替换安装目录里的 w2x，不修改 shell 或系统配置。
# sh 必须先读完函数才会执行末行调用，避免管道下载中断时执行半份安装逻辑。
main() {
set -eu

say() { printf '%s\n' "$*" >&2; }
fail() { say "w2x install: $*"; exit 1; }
case $(uname -s) in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) fail 'unsupported OS (expected Darwin or Linux)' ;;
esac
case $(uname -m) in
arm64 | aarch64) arch=arm64 ;;
x86_64 | amd64) arch=amd64 ;;
*) fail 'unsupported architecture (expected arm64 or amd64)' ;;
esac
if command -v curl >/dev/null 2>&1; then
	downloader=curl
elif command -v wget >/dev/null 2>&1; then
	downloader=wget
else
	fail 'curl or wget is required'
fi
if command -v sha256sum >/dev/null 2>&1; then
	checksum=sha256sum
elif command -v shasum >/dev/null 2>&1; then
	checksum=shasum
else
	fail 'sha256sum or shasum is required; checksum verification cannot be skipped'
fi
work=$(mktemp -d)
staged=''
cleanup() {
	[ -z "$staged" ] || rm -f "$staged"
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
fetch() {
	if [ "$downloader" = curl ]; then
		curl -fsSL --connect-timeout 15 --max-time 120 --retry 2 -o "$2" "$1"
	else
		wget -q --timeout=30 --tries=3 -O "$2" "$1"
	fi
}
if [ "${W2X_VERSION+x}" = x ]; then
	version=${W2X_VERSION#v}
else
	# 跟随网页重定向，不调用 GitHub API。wget 把重定向头写到 stderr。
	latest=https://github.com/mengli-xi/w2x/releases/latest
	if [ "$downloader" = curl ]; then
		resolved=$(curl -fsSL --connect-timeout 15 --max-time 120 --retry 2 -o /dev/null -w '%{url_effective}' "$latest")
	else
		wget --timeout=30 --tries=3 --server-response --spider "$latest" 2> "$work/redirects" || fail 'could not resolve the latest release tag'
		resolved=$(awk 'tolower($1) == "location:" {url=$2} END {print url}' "$work/redirects")
	fi
	case $resolved in
	https://github.com/mengli-xi/w2x/releases/tag/v* | /mengli-xi/w2x/releases/tag/v*) version=${resolved##*/}; version=${version#v} ;;
	*) fail 'could not resolve the latest release tag' ;;
	esac
fi
case $version in
*[!0-9A-Za-z.-]*) fail 'invalid W2X_VERSION characters' ;;
esac
printf '%s\n' "$version" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$' || fail 'invalid W2X_VERSION (expected 0.1.0 or v0.1.0)'
archive="w2x_${version}_${os}_${arch}.tar.gz"
base=${W2X_DOWNLOAD_BASE:-https://github.com/mengli-xi/w2x/releases/download}
fetch "${base%/}/v$version/$archive" "$work/$archive" || fail "could not download $archive"
fetch "${base%/}/v$version/checksums.txt" "$work/checksums.txt" || fail 'could not download checksums.txt'
# 只取当前包且必须恰好一行，不执行远端清单里的其他文件路径。
expected=$(awk -v name="$archive" '$2 == name {count++; hash=$1; if (NF != 2) bad=1} END {if (count != 1 || bad) exit 1; print hash}' "$work/checksums.txt") || fail 'missing or duplicate checksum entry'
printf '%s\n' "$expected" | grep -Eq '^[0-9a-fA-F]{64}$' || fail 'invalid checksum entry'
if [ "$checksum" = sha256sum ]; then
	actual=$(sha256sum "$work/$archive")
else
	actual=$(shasum -a 256 "$work/$archive")
fi
actual=${actual%% *}
expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')
[ "$actual" = "$expected" ] || fail 'checksum mismatch; nothing installed'
mkdir "$work/unpack"
tar -xzf "$work/$archive" -C "$work/unpack" w2x
[ -f "$work/unpack/w2x" ] && [ ! -L "$work/unpack/w2x" ] || fail 'archive does not contain a regular w2x binary'
chmod 0755 "$work/unpack/w2x"
found=$("$work/unpack/w2x" --version)
[ "$found" = "$version" ] || fail 'downloaded binary version does not match the release'
install_dir=${W2X_INSTALL_DIR:-$HOME/.local/bin}
mkdir -p "$install_dir"
install_dir=$(CDPATH='' cd -- "$install_dir" && pwd -P)
[ ! -d "$install_dir/w2x" ] || fail 'installation target is a directory'
# 同目录临时文件加 rename，下载、校验或复制失败均不破坏已有二进制。
staged=$(mktemp "$install_dir/.w2x.XXXXXX")
cp "$work/unpack/w2x" "$staged"
chmod 0755 "$staged"
mv -f "$staged" "$install_dir/w2x"
staged=''
installed=$("$install_dir/w2x" --version)
say "Installed w2x $installed to $install_dir/w2x"
case :${PATH:-}: in
*:"$install_dir":*) ;;
*)
	# 单引号转义允许安装路径包含空格或引号；只提示，不写 shell 配置。
	quoted=$(printf '%s' "$install_dir" | sed "s/'/'\\\\''/g")
	say "Add to PATH: export PATH='$quoted':\$PATH" ;;
esac
say 'Next: w2x setup (requires Node.js and npm)'
say 'Optional: w2x skills install (requires Node.js >= 22.20 and npm/npx)'
}

main "$@"
