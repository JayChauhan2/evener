#!/usr/bin/env bash
# Temporary measurements; removed before this branch is handed over.
set -uo pipefail
root=$PWD; out=$root/ios/build/probe; dd=$root/ios/build/DerivedData; kit=$root/ios/Packages/EvenerKit
mkdir -p "$out" ios/build/results ios/build/old ios/build/logs
stamp() { perl -MPOSIX -ne 'BEGIN{$|=1} print strftime("%H:%M:%S ",localtime),$_'; }
phase() {
  local name=$1 t rc; shift; t=$(date +%s)
  "$@" 2>&1 | stamp >"$out/$name.log"; rc=${PIPESTATUS[0]}
  echo "PHASE $name rc=$rc $(( $(date +%s) - t ))s"
  [ "$rc" = 0 ] || { grep -E 'error|✘' "$out/$name.log" | cut -c1-220 | head -10; tail -3 "$out/$name.log"; }
}
moves=0
fresh() {
  local d
  for d in Sources Tests; do
    moves=$((moves + 1)); mv "$kit/$d" "$root/ios/build/old/$moves"; cp -R "$root/ios/build/old/$moves" "$kit/$d"
  done
}
case "$1" in
kit-cas)
  cd "$kit" || exit 1
  export COMPILATION_CACHE_ENABLE_CACHING_DEFAULT=YES CompilationCachingCASPath=$root/ios/build/cas COMPILATION_CACHE_ENABLE_DIAGNOSTIC_REMARKS=YES
  b=(swift build --build-tests --disable-index-store -debug-info-format none -v)
  found() { du -sm "$root/ios/build/cas" 2>&1; find .build "$root/ios/build" -maxdepth 5 -iname '*cache*.noindex' 2>/dev/null | xargs du -sm 2>/dev/null; echo "  cache-compile-job $(grep -c -- '-cache-compile-job' "$out/$1.log") hits $(grep -ci 'cache hit\|replayed' "$out/$1.log") misses $(grep -ci 'cache miss' "$out/$1.log") $(grep 'Build complete' "$out/$1.log")"; }
  phase cold "${b[@]}"; found cold
  mv .build "$root/ios/build/b1"; fresh; phase replay "${b[@]}"; found replay
  printf '\nprivate func probeBody() -> Int { 1 }\n' >>Sources/EvenerCore/Board/BoardStore.swift
  mv .build "$root/ios/build/b2"; fresh; phase core-body "${b[@]}"; found core-body
  ;;
archive-tasks)
  t=$(date +%s)
  xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release -destination generic/platform=iOS \
    -onlyUsePackageVersionsFromResolvedFile -derivedDataPath "$dd" CODE_SIGNING_ALLOWED=NO \
    -resultBundlePath ios/build/a.xcresult archive -archivePath ios/build/a.xcarchive >"$out/a.log" 2>&1
  echo "PHASE archive $(( $(date +%s) - t ))s"
  xcrun xcresulttool get log --path ios/build/a.xcresult --type build --compact | python3 ios/tasks.py
  grep -E '^(SwiftCompile|SwiftDriver|SwiftEmitModule|ScanDependencies|CompileC) ' "$out/a.log" | cut -c1-140 | sort | uniq -c | sort -rn | head -40
  ;;
build)
  xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 \
    -onlyUsePackageVersionsFromResolvedFile -derivedDataPath "$dd" COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO \
    build-for-testing >"$out/build.log" 2>&1 || { tail -20 "$out/build.log"; exit 1; }
  time gtar -C "$dd/Build" -I 'zstd -T0' -cf ios/build/products.tar.zst Products; ls -la ios/build/products.tar.zst
  ;;
sim-*)
  variant=${1#sim-}
  mkdir -p "$dd/Build"; time gtar -C "$dd/Build" -I zstd -xf ios/build/products.tar.zst
  run=$(ls "$dd"/Build/Products/*.xctestrun)
  tests="-only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine"
  case "$variant" in *views) tests="-only-testing:EvenerShareTests -only-testing:EvenerViewTests" ;; esac
  runtime=$(xcrun simctl list runtimes -j | python3 -c 'import json,sys; print([r["runtimeRoot"] for r in json.load(sys.stdin)["runtimes"] if r["identifier"].endswith("iOS-27-1")][0])')
  if [ "$variant" = base ]; then ls "$runtime/System/Library/LaunchDaemons" | wc -l; ls "$runtime/System/Library/LaunchDaemons" | tr '\n' ' '; echo; fi
  jobs=()
  case "$variant" in
  noapsd*) jobs=(com.apple.apsd) ;;
  lean*) jobs=(com.apple.apsd com.apple.mobileassetd com.apple.chronod com.apple.amsengagementd com.apple.intelligenceplatformd com.apple.intelligencecontextd com.apple.diagnosticd com.apple.cloudd com.apple.nsurlsessiond) ;;
  esac
  off=(); for j in ${jobs[@]+"${jobs[@]}"}; do off+=("--disabledJob=$j"); [ -e "$runtime/System/Library/LaunchDaemons/$j.plist" ] || echo "no such job file: $j"; done
  first=(); case "$variant" in *nice*) first=(sudo nice -n -20 sudo -u "$(id -un)") ;; esac
  case "$variant" in base*) ;; *) sudo mdutil -a -i off ;; esac
  udid=$(xcrun simctl create probe com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1)
  began=$(date +%s)
  ( while :; do echo "$(date +%H:%M:%S) load $(sysctl -n vm.loadavg) $(top -l 2 -s 2 -n 0 | grep 'CPU usage' | tail -1)"; sleep 20; done ) >"$out/sample.log" 2>&1 & sampling=$!
  phase boot xcrun simctl boot "$udid" ${off[@]+"${off[@]}"}
  phase status xcrun simctl bootstatus "$udid"
  # shellcheck disable=SC2086
  phase test ${first[@]+"${first[@]}"} xcodebuild -xctestrun "$run" -destination "platform=iOS Simulator,id=$udid" -resultBundlePath ios/build/results/t.xcresult -parallel-testing-enabled NO $tests test-without-building
  echo "TOTAL $variant $(( $(date +%s) - began ))s"
  grep -E "Command line invocation|Running tests|Test Suite 'Selected tests' started|Test Case .*(passed|failed)|Test run with|TEST EXECUTE|Testing started|✘" "$out/test.log" | cut -c1-140
  kill "$sampling"
  echo "== processes by CPU time"; ps -Axo time=,rss=,comm= | sort -t: -k1,1nr -k2,2nr | awk '{n=split($0,p,"/"); print $1,$2,p[n]}' | head -25
  phase delete xcrun simctl delete "$udid"
  echo "== samples"; cat "$out/sample.log"
  ;;
esac
