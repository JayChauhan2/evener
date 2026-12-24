#!/usr/bin/env bash
# Run a CI selection against the generated project on a fresh Duo.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/test-ci-simulator.sh RESULT_NAME -only-testing:TARGET[/CLASS[/TEST]] ...

Builds the scheme's test targets, then runs the selection on a new iPhone Duo.
Prints how long each took, starting the simulator counting as part of the run,
then the result of each test. Run from the repository root after generating the Swift project.
Results and full logs go to ios/build/logs/.
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
if [[ $# -lt 2 || "$2" != -only-testing:* ]]; then
  usage >&2
  exit 2
fi
result="$1"
shift
mkdir -p ios/build/logs
build_log="ios/build/logs/$result-build.log"
test_log="ios/build/logs/$result-test.log"
derived=ios/build/DerivedData

began=$SECONDS
took() {
  echo "$1 took $((SECONDS - began)) s"
  began=$SECONDS
}

device="$(xcrun simctl create "Evener $result $GITHUB_RUN_ID" com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1)"
trap 'xcrun simctl delete "$device"' EXIT

# A second build in one checkout would find the first one's run file.
rm -f "$derived"/Build/Products/*.xctestrun
# Without an index or debug information, which nobody opens on a CI runner.
# A compile whose inputs and flags are all in the compile cache is taken from
# there (ios/scripts/saved-build.sh).
xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug \
  -destination "platform=iOS Simulator,id=$device" -onlyUsePackageVersionsFromResolvedFile \
  -derivedDataPath "$derived" -showBuildTimingSummary \
  COMPILATION_CACHE_ENABLE_CACHING=YES COMPILATION_CACHE_CAS_PATH="$PWD/ios/build/CompilationCache" \
  COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO build-for-testing >"$build_log" 2>&1 || {
  grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$build_log" | sort -u | head -40 || true
  echo "BUILD FAILED. Full log: $build_log"
  exit 1
}
sed -n '/^Build Timing Summary/,$p' "$build_log"
took "Building the test targets"

# xcodebuild starts the simulator, and only now. A simulator's first start
# keeps every core of a CI runner busy for many minutes: a compiler beside it
# takes several times as long, and an xcodebuild launched after it takes
# minutes just to load.
status=0
xcodebuild -xctestrun "$(ls "$derived"/Build/Products/*.xctestrun)" \
  -destination "platform=iOS Simulator,id=$device" \
  -resultBundlePath "ios/build/logs/$result.xcresult" \
  -parallel-testing-enabled NO "$@" test-without-building >"$test_log" 2>&1 || status=$?
took "Starting the simulator and running the tests"

results="$(grep -E "^Test Case .* (passed|failed) |(✔|✘) Test .* (passed|failed) after |✘ Test .* recorded an issue |error:" "$test_log" || true)"
echo "$results"
if [[ "$status" -ne 0 ]]; then
  echo "TESTS FAILED. Full log: $test_log"
  exit 1
fi
if [[ -z "$results" ]]; then
  echo "NO TEST RAN. Full log: $test_log"
  exit 1
fi
