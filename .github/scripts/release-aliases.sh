#!/usr/bin/env bash
set -euo pipefail

# 同一核心版本的正式版排在所有 beta 之前，数字段按数值排序。
refs=$(git -c versionsort.suffix=-beta. ls-remote --refs --tags --sort=-v:refname origin 'v*')
stable=
highest=
found=false
while read -r _ ref; do
  tag=${ref#refs/tags/}
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-beta\.[1-9][0-9]*)?$ ]] || continue
  if [[ "$tag" == "$1" ]]; then found=true; fi
  if [[ -z "$highest" ]]; then highest=$tag; fi
  if [[ -z "$stable" && "$tag" != *-beta.* ]]; then stable=$tag; fi
done <<< "$refs"

if [[ "$found" != true ]]; then
  echo "Release tag missing or invalid on origin: $1" >&2
  exit 1
fi

aliases=()
if [[ "$1" == "$stable" ]]; then aliases+=(latest); fi
if [[ "$1" == "$highest" ]]; then aliases+=(beta); fi
printf '%s\n' "${aliases[*]}"
