#!/usr/bin/env bash
# Time the iPhone check's Mac jobs on one Mac, all at once, as CI would.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/mac-trial.sh [ROUNDS]

Builds everything from scratch once, then runs ROUNDS rounds (default 10). Each
round runs the iPhone check's five slow jobs at the same time: the two simulator
jobs, the archive, the kit's tests and the pairing test. As small pull requests
would, odd rounds change one line of a view and even rounds one line of
EvenerCore, which most of the app is built on. The app jobs start from the last
round's compile cache; the kit and pairing compile from scratch, as they do in
CI. It prints and saves how long each job took and whether it passed.

Run it in a clone made for this, which can be deleted afterwards. Everything it
writes stays under trial/ there, apart from what Xcode, Swift and Go keep in
their own caches. Each simulator job creates its own iPhone simulator and
deletes it at the end. The pairing test runs a hub of its own with a home of its
own. The jobs see none of this shell's variables, such as API keys. It installs
nothing, needs no administrator rights and keeps the Mac awake while it runs.
Someone must be logged in to the desktop. Stop it with Ctrl-C.
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
rounds="${1:-10}"
[[ "$rounds" =~ ^[1-9][0-9]*$ ]] || { usage >&2; exit 2; }

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
trial="$root/trial"
results="$trial/results.tsv"
lanes="session share-and-views archive kit pairing"

missing=0
need() { echo "mac-trial.sh: $1" >&2; missing=1; }
[[ "$(uname)" == Darwin ]] || need "this only runs on a Mac."
if command -v xcodebuild >/dev/null && xcode="$(xcodebuild -version 2>/dev/null)"; then
  xcode="$(echo "$xcode" | tr '\n' ' ')"
  [[ "$xcode" == "Xcode 27."* ]] || need "Xcode 27 is needed, this is $xcode. Set DEVELOPER_DIR to use another one."
  [[ "$xcode" == "Xcode 27.2 "* ]] || echo "Note: CI uses Xcode 27.2, this is $xcode"
  xcrun simctl list runtimes | grep 'SimRuntime.iOS-27-1' >/dev/null || need "the iOS 27.1 simulator is missing. Xcode installs it under Settings, Components."
  xcrun simctl list devicetypes | grep 'iPhone-Duo' >/dev/null || need "this Xcode has no iPhone Duo simulator."
else
  need "Xcode is missing, or has not been opened once to finish its set-up."
fi
command -v go >/dev/null || need "Go is missing. The pairing test builds a hub with it."
free_gb="$(df -Pk "$root" | awk 'NR == 2 { print int($4 / 1048576) }')"
[[ "$free_gb" -ge 40 ]] || need "40 GB of free disk space is needed, there are $free_gb GB."
[[ "$missing" == 0 ]] || exit 2

if [[ -e "$trial" ]]; then
  echo "mac-trial.sh: $trial exists already. Delete it to start over." >&2
  exit 2
fi
mkdir -p "$trial/logs"

# Each job gets a process group of its own, so stopping one also stops the
# Xcode it started. A simulator job then deletes its simulator.
set -m
children=""
stop() {
  trap - INT TERM HUP
  echo "Stopping."
  for child in $children $awake; do kill -TERM -- "-$child" 2>/dev/null || true; done
  wait
  exit 130
}
trap stop INT TERM HUP
caffeinate -i -w $$ &
awake=$!
disown

# XcodeGen at the version and checksum CI uses
# (.github/actions/ios-swift-project).
curl --fail --silent --show-error --location --retry 3 \
  https://github.com/yonaskolb/XcodeGen/releases/download/2.46.0/xcodegen.zip -o "$trial/xcodegen.zip"
(cd "$trial" && echo "4d9e34b62172d645eed6457cac13fc222569974098ef4ee9c3368bedf0196806  xcodegen.zip" | shasum -a 256 -c - >/dev/null)
unzip -q "$trial/xcodegen.zip" -d "$trial"

for lane in $lanes; do
  git -C "$root" worktree add --quiet --force --detach "$trial/$lane"
  (
    cd "$trial/$lane"
    [[ "$lane" != kit && "$lane" != pairing ]] || exit 0
    "$trial/xcodegen/bin/xcodegen" generate --quiet --spec ios/project.yml
    resolution="ios/Evener.xcodeproj/project.xcworkspace/xcshareddata/swiftpm"
    mkdir -p "$resolution"
    cp ios/Package.resolved "$resolution/Package.resolved"
  )
done

run_lane() {
  local lane="$1" round="$2" began=$SECONDS verdict=pass
  cd "$trial/$lane"
  # What CI hands from run to run is the compile cache, not the build folder.
  rm -rf ios/build/DerivedData ios/build/Evener.xcarchive ios/build/logs ios/build/hub ios/Packages/EvenerKit/.build
  case "$lane" in
    session) set -- ios/scripts/test-ci-simulator.sh session -only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine ;;
    share-and-views) set -- ios/scripts/test-ci-simulator.sh share-and-views -only-testing:EvenerShareTests -only-testing:EvenerViewTests ;;
    archive) set -- ios/scripts/archive-release.sh ;;
    kit) set -- ios/scripts/test-kit.sh ;;
    pairing) set -- ios/scripts/test-live.sh --filter 'AppModelLiveTests/(onlyTheApprovedReceiverCanCollectTheHubCredentialAfterThePairingScreenCloses|theAppModelConnectsAndLoadsTheHubsEmptyBoard)' ;;
  esac
  env -i HOME="$HOME" PATH="$PATH" USER="$(id -un)" LOGNAME="$(id -un)" SHELL=/bin/bash LANG=en_US.UTF-8 \
    TMPDIR="${TMPDIR:-/tmp}" ${DEVELOPER_DIR:+DEVELOPER_DIR="$DEVELOPER_DIR"} \
    CI=1 GITHUB_RUN_ID="trial-$round" "$@" >"$trial/logs/$round-$lane.log" 2>&1 || verdict=FAIL
  printf '%s\t%s\t%s\t%s\n' "$round" "$lane" "$((SECONDS - began))" "$verdict" | tee -a "$results"
  [[ "$verdict" == pass ]] || cp -R ios/build/logs "$trial/logs/$round-$lane" 2>/dev/null || true
}

run_together() {
  local round="$1" edited="$2" began=$SECONDS lane
  children=""
  for lane in $lanes; do
    run_lane "$lane" "$round" &
    children="$children $!"
  done
  wait $children || true
  children=""
  printf '%s\t%s\t%s\t%s\n' "$round" "whole round, $edited edited" "$((SECONDS - began))" - | tee -a "$results"
}

{
  echo "# $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cores, $(($(sysctl -n hw.memsize) / 1073741824)) GB, macOS $(sw_vers -productVersion), $xcode"
  echo "# $(git -C "$root" rev-parse --short=10 HEAD); load before the start:$(uptime | sed 's/.*averages*://')"
  printf 'round\tjob\tseconds\tresult\n'
} | tee "$results"

echo "From scratch, one job after the other:"
for lane in $lanes; do
  run_lane "$lane" scratch &
  children="$!"
  wait "$children" || true
done
for round in $(seq "$rounds"); do
  if ((round % 2)); then
    edited="a view" file=ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardView.swift
  else
    edited=EvenerCore file=ios/Packages/EvenerKit/Sources/EvenerCore/App/AppModel.swift
  fi
  for lane in $lanes; do
    echo "private let trialRound$round = $round" >>"$trial/$lane/$file"
  done
  run_together "$round" "$edited"
done
kill "$awake" 2>/dev/null || true

echo
for edited in "a view" EvenerCore; do
  echo "Whole rounds with $edited edited, slowest first, in seconds: $(awk -F'\t' -v job="whole round, $edited edited" '$2 == job { print $3 }' "$results" | sort -rn | tr '\n' ' ')"
done
echo "Failed jobs in $rounds rounds: $(awk -F'\t' '$4 == "FAIL" && $1 != "scratch"' "$results" | wc -l | tr -d ' ')"
echo "Results: $results"
