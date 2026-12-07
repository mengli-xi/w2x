#!/bin/sh
# 证明 Makefile 的构建目标确实清掉了外部 build tag。
#
# 三种情形，任何一条不成立都失败：
# 1. 环境里设了 GOFLAGS=-tags=personal 时，`make build` 仍然产出 distribution 的 w2x；
# 2. 环境里设了别的 -tags 时，`make build-personal` 仍然产出 personal 的 w2x-personal；
# 3. verify-flavor.sh 在 flavor 不符时会删除产物并以 1 退出（守卫本身有效）。
#
# 产物都编到临时目录，不碰仓库 bin/，也不需要 HOME 或 Whistle。
set -eu

repo=$(cd "$(dirname "$0")/.." && pwd)
GO=${GO:-go}
tmp=$(mktemp -d "${TMPDIR:-/tmp}/w2x-flavor-check.XXXXXX")
trap 'rm -rf "$tmp"' EXIT INT TERM

fail() {
	echo "check-flavor: $*" >&2
	exit 1
}

# 1. 外部 personal tag 不能污染默认构建。
env GOFLAGS=-tags=personal make -s -C "$repo" build BIN_DIR="$tmp/dist" GO="$GO" ||
	fail "make build failed with GOFLAGS=-tags=personal"
GO="$GO" "$repo/scripts/verify-flavor.sh" "$tmp/dist/w2x" distribution ||
	fail "make build produced a personal binary from GOFLAGS=-tags=personal"

# 2. 外部别的 tag 不能挡住 personal 构建。
env GOFLAGS=-tags=distribution make -s -C "$repo" build-personal BIN_DIR="$tmp/personal" GO="$GO" ||
	fail "make build-personal failed with an unrelated GOFLAGS"
GO="$GO" "$repo/scripts/verify-flavor.sh" "$tmp/personal/w2x-personal" personal ||
	fail "make build-personal did not produce a personal binary"

# 3. 守卫负向自检：distribution 产物被当成 personal 校验时必须失败，并且不再留在磁盘上。
cp "$tmp/dist/w2x" "$tmp/wrong-flavor"
if GO="$GO" "$repo/scripts/verify-flavor.sh" "$tmp/wrong-flavor" personal 2>/dev/null; then
	fail "verify-flavor.sh accepted a distribution binary as personal"
fi
if [ -e "$tmp/wrong-flavor" ]; then
	fail "verify-flavor.sh kept the rejected binary"
fi
