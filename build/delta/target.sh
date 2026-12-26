#!/usr/bin/env bash
# target 为一个平台目标生成在线更新用的 .zst 整包与来自最近 3 个正式版的差分补丁并上传到该版本的 Release，更新清单片段写到 update-<平台目标>.json
# 用法：build/delta/target.sh <版本标签> <平台目标> <可执行文件> <输出目录>
set -euo pipefail
tag=$1
target=$2
binary=$3
dist=$4
# min_from 是带差分更新器的最早版本
min_from=v0.4.0
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

level=19
case "$target" in
  windows-*) asset="$target.exe.zst" ;;
  # AppImage 内部已是 zstd，高级别压不小
  *-appimage) asset="${target%-appimage}.AppImage.zst"; level=3 ;;
  *) asset="$target.bin.zst" ;;
esac

CGO_ENABLED=0 GOOS='' GOARCH='' go build -mod=readonly -o "$work/delta" ./build/delta

prevs=$(gh release list -R Mag1cFall/AIStudio2API --limit 8 --exclude-drafts --exclude-pre-releases --json tagName -q '.[].tagName' | grep -vxF "$tag" |
  while read -r prev; do printf '%s\n%s\n' "$min_from" "$prev" | sort -V -C && echo "$prev"; done | head -n 3 || true)
for prev in $prevs; do
  (gh release download -R Mag1cFall/AIStudio2API "$prev" --pattern "aistudio2api-$prev-$asset" -O - | zstd -dqo "$work/$prev") || rm -f "$work/$prev" &
done
wait
olds=()
for prev in $prevs; do
  if [[ -f "$work/$prev" ]]; then
    olds+=("$prev=$work/$prev")
  else
    echo "::warning::下载 $prev 的 $asset 失败，本次没有来自该版本的差分补丁"
  fi
done

"$work/delta" -tag "$tag" -target "$target" -new "$binary" -full "$dist/aistudio2api-$tag-$asset" -level "$level" \
  -manifest "$dist/update-$target.json" ${olds[@]+"${olds[@]}"}

shopt -s nullglob
gh release upload "$tag" --clobber "$dist/aistudio2api-$tag-$asset" "$dist"/*-to-"$tag-$target".bsz
