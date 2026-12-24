#!/usr/bin/env bash
# Hand what a push to main compiled to the runs after it.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/saved-build.sh pack KIND
       ios/scripts/saved-build.sh restore KIND

pack writes what this job compiled to ios/build/saved-build.tar and prints
name=NAME for $GITHUB_OUTPUT, the name to upload it under as an artifact.
restore puts the newest one that a push to main uploaded where the build looks
for it, or says there is none.

KIND is one of:
  kit        EvenerKit's .build directory, with the time and digest of each
             source it was built from (ios/scripts/build-tree.py)
  simulator  Xcode's compile cache for the Debug app and its tests
  archive    Xcode's compile cache for the Release archive

Run it from the repository root of a hosted runner, after selecting Xcode and
before building. restore needs GH_TOKEN with actions: read. When it fails, it
leaves nothing behind, and the build that follows starts from scratch.
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
if [[ $# -ne 2 || ! "$1" =~ ^(pack|restore)$ || ! "$2" =~ ^(kit|simulator|archive)$ ]]; then
  usage >&2
  exit 2
fi
command="$1"
kind="$2"

# macOS's own tar drops the fractions of a second that build tools compare.
tar="$(command -v gtar || command -v tar)"
# Compiled modules record the SDK they were made from by path and time, so a
# build is good for one runner image and one Xcode.
xcode="$(xcodebuild -version | awk '/^Build version/ { print $3 }')"
name="ios-build-$kind-${ImageVersion:?}-xcode-${xcode:?}"
case "$kind" in
  kit) saved=ios/Packages/EvenerKit/.build ;;
  *) saved=ios/build/CompilationCache ;;
esac

if [[ "$command" == pack ]]; then
  if [[ "$kind" == kit ]]; then
    ios/scripts/build-tree.py record "$saved/sources.json" ios/Packages/EvenerKit >&2
  fi
  mkdir -p ios/build
  "$tar" --posix -cf ios/build/saved-build.tar -C "$(dirname "$saved")" "$(basename "$saved")"
  du -sh "$saved" >&2
  echo "name=$name"
  exit 0
fi

# Any pull request can upload an artifact under this name. A run that GitHub
# lists as a push to main ran main's own code, so only those are asked.
artifact=""
actions="repos/${GITHUB_REPOSITORY:?}/actions"
runs="$(gh api "$actions/workflows/ios-swift.yml/runs?branch=main&event=push&per_page=10" \
  --jq '.workflow_runs[] | select(.event == "push" and .head_branch == "main") | .id')"
for run in $runs; do
  artifact="$(gh api "$actions/runs/$run/artifacts?name=$name" \
    --jq '[.artifacts[] | select(.expired | not)][0].id // empty')"
  [[ -z "$artifact" ]] || break
done
if [[ -z "$artifact" ]]; then
  echo "No push to main has saved $name lately. Building from scratch."
  exit 0
fi

unpacked=ios/build/unpacked
mkdir -p "$unpacked"
trap 'rm -rf ios/build/unpacked ios/build/saved-build.zip' EXIT
gh api "$actions/artifacts/$artifact/zip" >ios/build/saved-build.zip
echo "Downloaded $name of run $run in $SECONDS s: $(wc -c <ios/build/saved-build.zip) bytes"
unzip -p ios/build/saved-build.zip saved-build.tar | "$tar" -xf - -C "$unpacked"
if [[ "$kind" == kit ]]; then
  ios/scripts/build-tree.py restore "$unpacked/.build/sources.json" ios/Packages/EvenerKit
fi
mkdir -p "$(dirname "$saved")"
mv "$unpacked/$(basename "$saved")" "$saved"
echo "Restored $saved in $SECONDS s"
