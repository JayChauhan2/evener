#!/usr/bin/env bash
# Replace DIR with the Go build cache that a push to main last uploaded.
#
# Usage: go-cache-artifact.sh NAME DIR
#
# NAME is the artifact .github/actions/go-cache-save uploads for one kind. Needs
# GH_TOKEN and GITHUB_REPOSITORY. Exits 0 only once DIR holds the whole cache.
# On any failure, and when main has uploaded none lately, it leaves DIR as it was.
set -euo pipefail

name=$1 dir=$2
actions="repos/${GITHUB_REPOSITORY:?}/actions"

# Any pull request can upload an artifact under any name, so none is looked up by
# name across the repository. Only a run that GitHub says was started by a push
# to this repository's main, and so ran main's own code, is asked for one.
runs="$(gh api "$actions/workflows/ci.yml/runs?branch=main&event=push&per_page=10" |
	jq -r --arg repository "$GITHUB_REPOSITORY" '.workflow_runs[]
		| select(.event == "push" and .head_branch == "main" and .path == ".github/workflows/ci.yml"
			and .head_repository.full_name == $repository)
		| .id')"
artifact=""
for run in $runs; do
	artifact="$(gh api "$actions/runs/$run/artifacts?name=$name" |
		jq -r --arg name "$name" '[.artifacts[] | select(.name == $name and (.expired | not))][0].id // empty')"
	[ -z "$artifact" ] || break
done
if [ -z "$artifact" ]; then
	echo "No recent push to main uploaded $name." >&2
	exit 1
fi

# Unpacked beside DIR and moved into place whole, so an interrupted or damaged
# download never leaves part of a cache behind.
mkdir -p "$(dirname "$dir")"
work="$(mktemp -d "$(dirname "$dir")/go-cache-artifact.XXXXXX")"
trap 'rm -rf "$work"' EXIT
mkdir "$work/cache"
gh api "$actions/artifacts/$artifact/zip" >"$work/download.zip"
unzip -p "$work/download.zip" | zstd -dc | tar -xf - -C "$work/cache"
if [ -e "$dir" ]; then
	mv "$dir" "$work/previous"
fi
mv "$work/cache" "$dir"
echo "Restored $name from run $run in ${SECONDS}s."
