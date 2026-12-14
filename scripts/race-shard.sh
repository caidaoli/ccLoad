#!/usr/bin/env bash
# Runs race tests with the slow package split across processes.
#
# Go runs a package's non-parallel tests one at a time before releasing its
# t.Parallel tests, so one large package keeps a single core busy for minutes.
# Separate processes keep those tests sequential within each process, so tests
# that change process-global state stay safe.
#
# Usage: race-shard.sh SHARD_PACKAGE SHARDS PACKAGE_PATTERN...
# Env:   GOTAGS, RACE_P, RACE_PARALLEL
set -euo pipefail

shard_pkg=$1
shards=$2
shift 2
tags=${GOTAGS:-sonic}
p=${RACE_P:-4}
parallel=${RACE_PARALLEL:-$p}
# Test fixtures can launch multiple race-instrumented child processes in sequence.
export GORACE=${GORACE:-atexit_sleep_ms=0}

shard_info=$(go list -tags "$tags" -f '{{.ImportPath}} {{.Dir}}' "$shard_pkg")
shard_path=${shard_info%% *}
shard_dir=${shard_info#* }
cache="$(go env GOCACHE)/ccload-race"
mkdir -p "$cache"
tmp=$(mktemp -d "$cache/run.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT

packages=$(go list -tags "$tags" "$@")
others=()
while IFS= read -r pkg; do
	[[ $pkg == "$shard_path" ]] || others+=("$pkg")
done <<<"$packages"

bin="$tmp/shard.test"
# Let Go validate the previous link by build ID. Each run owns its binary,
# so concurrent runs can build and execute different revisions safely.
cached="$cache/${shard_path//\//_}.test"
if [[ -f $cached ]]; then
	mv "$cached" "$bin" 2>/dev/null || [[ ! -e $cached ]]
fi
go test -tags "$tags" -race -c -o "$bin" "$shard_pkg"

tests=$(cd "$shard_dir" && "$bin" -test.list '^Test')
patterns=()
i=0
while IFS= read -r name; do
	[[ $name == Test* ]] || continue
	idx=$((i % shards))
	patterns[idx]="${patterns[idx]:+${patterns[idx]}|}$name"
	i=$((i + 1))
done <<<"$tests"

pids=()
logs=()
labels=()
for idx in "${!patterns[@]}"; do
	log="$tmp/shard$idx.log"
	(cd "$shard_dir" && exec "$bin" -test.run "^(${patterns[idx]})\$" -test.parallel "$parallel" -test.timeout 20m) >"$log" 2>&1 &
	pids+=("$!")
	logs+=("$log")
	labels+=("$shard_path shard $((idx + 1))/$shards")
done
if ((${#others[@]})); then
	log="$tmp/others.log"
	go test -tags "$tags" -race -p "$p" -parallel "$parallel" "${others[@]}" >"$log" 2>&1 &
	pids+=("$!")
	logs+=("$log")
	labels+=("other packages")
fi

status=0
for k in "${!pids[@]}"; do
	if wait "${pids[k]}"; then
		echo "ok   ${labels[k]}"
	else
		status=1
		echo "FAIL ${labels[k]}"
		cat "${logs[k]}"
	fi
done
mv -f "$bin" "$cached"
exit "$status"
