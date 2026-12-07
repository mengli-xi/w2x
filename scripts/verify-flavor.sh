#!/bin/sh
# 校验构建产物与文件名约定一致：bin/w2x 必须是 distribution，bin/w2x-personal 必须带 personal tag。
#
# 用 `go version -m` 读构建信息里的 `-tags`：它记录实际参与编译的 tag 全集，包括从 GOFLAGS 带进来
# 的 tag，所以构建脚本漏清 GOFLAGS 也能查出来。flavor 不符时直接删掉产物再失败，避免错误 flavor 的
# 二进制留在 bin/ 里被当成分发产物使用。
#
# 用法：verify-flavor.sh <产物路径> <distribution|personal>
set -eu

binary=${1:-}
want=${2:-}
if [ -z "$binary" ] || [ -z "$want" ]; then
	echo "usage: verify-flavor.sh <binary> <distribution|personal>" >&2
	exit 2
fi
case $want in
distribution | personal) ;;
*)
	echo "verify-flavor: unknown flavor '$want'" >&2
	exit 2
	;;
esac
GO=${GO:-go}

if [ ! -f "$binary" ]; then
	echo "verify-flavor: $binary does not exist" >&2
	exit 1
fi

# GOFLAGS= 只影响本脚本里的每一条 go 命令，不改调用方环境。
tags=$(GOFLAGS= "$GO" version -m "$binary" | sed -n 's/^[[:space:]]*build[[:space:]]*-tags=//p' | tr ',' ' ')
has_personal=no
for tag in $tags; do
	tag=$(printf '%s' "$tag" | tr -d '"')
	if [ "$tag" = personal ]; then
		has_personal=yes
	fi
done

if [ "$want" = personal ] && [ "$has_personal" = no ]; then
	rm -f "$binary"
	echo "verify-flavor: $binary was built without the personal tag" >&2
	exit 1
fi
if [ "$want" = distribution ] && [ "$has_personal" = yes ]; then
	rm -f "$binary"
	echo "verify-flavor: $binary was built with the personal tag; distribution artifacts must not carry it" >&2
	exit 1
fi
