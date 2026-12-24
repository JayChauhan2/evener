#!/usr/bin/env bash
# Temporary measurements; removed before this branch is handed over.
set -euo pipefail
kind=$2 edit=${3:-}
pairing='AppModelLiveTests/(onlyTheApprovedReceiverCanCollectTheHubCredentialAfterThePairingScreenCloses|theAppModelConnectsAndLoadsTheHubsEmptyBoard)'
lane() {
  local t=$SECONDS
  case "$1" in
    kit) ios/scripts/test-kit.sh | grep -E "Build complete|Test run|took" ;;
    pairing) ios/scripts/test-live.sh --filter "$pairing" | grep -E "Build complete|Test run|took|hub" ;;
    archive) ios/scripts/archive-release.sh ;;
    simulator)
      if [ "$edit" = core ]; then set -- share-and-views -only-testing:EvenerShareTests -only-testing:EvenerViewTests
      else set -- session -only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine; fi
      ios/scripts/test-ci-simulator.sh "$@" | grep -E "took|passed|failed" | tail -8 ;;
  esac
  echo "LANE $kind $edit $((SECONDS - t))s"
}
mkdir -p ios/build
if [ "$1" = use ]; then
  case "$edit" in
    core) printf '\nprivate func probeBody() -> Int { 1 }\n' >>ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardRow.swift ;;
    view) printf '\nprivate func probeBody() -> Int { 1 }\n' >>ios/Packages/EvenerUI/Sources/EvenerUI/DebugScreen.swift ;;
  esac
  # This run stands in for a push to main; the shipped script asks for those.
  sed -i '' "s|^for run in .*|for run in $GITHUB_RUN_ID; do|" ios/scripts/saved-build.sh
  grep -c "for run in $GITHUB_RUN_ID" ios/scripts/saved-build.sh
  saved=$kind; [ "$saved" != pairing ] || saved=kit
  t=$SECONDS; ios/scripts/saved-build.sh restore "$saved"; echo "RESTORE $saved $((SECONDS - t))s"
fi
lane "$kind"
