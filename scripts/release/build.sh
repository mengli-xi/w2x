#!/bin/sh
# 只构建 distribution；输出目录只允许发布包与校验文件，拒绝清理混有其他文件的目录。
set -eu

if [ "$#" -ne 1 ] || ! printf '%s\n' "$1" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'; then
	echo 'usage: scripts/release/build.sh <version> (e.g. 0.1.0 or 0.1.0-rc.1; no v prefix)' >&2
	exit 2
fi
version=$1
case $version in
*[!0-9A-Za-z.-]*) echo 'release: invalid version characters' >&2; exit 2 ;;
esac
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
GO=${GO:-go}
out=${DIST_DIR:-dist}
case $out in /*) ;; *) out=$root/$out ;; esac
[ ! -L "$out" ] || { echo 'release: output directory must not be a symlink' >&2; exit 1; }
mkdir -p "$out"
out=$(CDPATH='' cd -- "$out" && pwd -P)
case $out in / | "$root") echo 'release: unsafe output directory' >&2; exit 1 ;; esac
# 先检查所有条目，再删除本脚本的旧产物；DIST_DIR 指错时不删除无关文件。
for file in "$out"/* "$out"/.[!.]* "$out"/..?*; do
	[ -e "$file" ] || [ -L "$file" ] || continue
	case ${file##*/} in
	w2x_*.tar.gz | checksums.txt)
		[ -f "$file" ] && [ ! -L "$file" ] || { echo 'release: unexpected output entry' >&2; exit 1; } ;;
	*) echo 'release: output directory contains unrelated files' >&2; exit 1 ;;
	esac
done
rm -f "$out"/w2x_*.tar.gz "$out/checksums.txt"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
export COPYFILE_DISABLE=1
cp LICENSE README.md "$work/"
# GNU tar 和 macOS bsdtar 的所有权参数不同；ustar 不携带扩展属性或构建机用户名。
if tar --version | grep -q 'GNU tar'; then
	tar_kind=gnu
else
	tar_kind=bsd
fi
for os in darwin linux; do
	for arch in arm64 amd64; do
		# -s -w 去掉符号表和 DWARF，包体积约减半；panic 栈依赖的 pclntab 和 build info 不受影响。
		# trimpath 去掉编译机绝对路径。
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch GOFLAGS='' "$GO" build -trimpath \
			-ldflags "-s -w -X w2x/internal/buildinfo.Version=$version" -o "$work/w2x" ./cmd/w2x
		GO="$GO" sh scripts/verify-flavor.sh "$work/w2x" distribution
		archive="w2x_${version}_${os}_${arch}.tar.gz"
		if [ "$tar_kind" = gnu ]; then
			tar --format=ustar --owner=0 --group=0 --numeric-owner -cf "$work/package.tar" -C "$work" w2x LICENSE README.md
		else
			tar --format=ustar --uid 0 --gid 0 --uname '' --gname '' -cf "$work/package.tar" -C "$work" w2x LICENSE README.md
		fi
		gzip -n -c "$work/package.tar" > "$out/$archive"
	done
done
cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
	sha256sum w2x_*.tar.gz > checksums.txt
elif command -v shasum >/dev/null 2>&1; then
	shasum -a 256 w2x_*.tar.gz > checksums.txt
else
	echo 'release: sha256sum or shasum is required' >&2
	exit 1
fi
printf 'Release artifacts: %s\n' "$out"
