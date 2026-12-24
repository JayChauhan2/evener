#!/usr/bin/env bash
# Temporary measurements; removed before this branch is handed over.
set -uo pipefail
root=$PWD
out=$root/ios/build/probe
cas=$root/ios/build/cas
dd=$root/ios/build/DerivedData
kit=$root/ios/Packages/EvenerKit
mkdir -p "$out" ios/build/results ios/build/old
stamp() { perl -MPOSIX -ne 'BEGIN{$|=1} print strftime("%H:%M:%S ",localtime),$_'; }
phase() {
  local name=$1 t rc; shift; t=$(date +%s)
  "$@" 2>&1 | stamp >"$out/$name.log"; rc=${PIPESTATUS[0]}
  echo "PHASE $name rc=$rc $(( $(date +%s) - t ))s swiftcompile=$(grep -cE '^[0-9:]+ (SwiftCompile|CompileSwift) ' "$out/$name.log") hits=$(grep -ci 'cache hit\|replayed' "$out/$name.log") misses=$(grep -ci 'cache miss' "$out/$name.log")"
  sed -n '/Build Timing Summary/,$p' "$out/$name.log" | grep -E 'tasks?\)' | head -5
  [ "$rc" = 0 ] || { grep -E 'error|✘' "$out/$name.log" | cut -c1-220 | head -10; }
}
gaps() { # where a log stood still for 4 s or more
  perl -ne 'my ($h,$m,$s,$l)=/^(\d\d):(\d\d):(\d\d) (.*)/ or next; my $t=$h*3600+$m*60+$s;
    print "  first ".substr($l,0,110)." at $h:$m:$s\n" unless defined $p;
    printf "  +%ds at %s:%s:%s | %s\n      -> %s\n",$t-$p,$h,$m,$s,substr($q,0,110),substr($l,0,110) if defined $p && $t-$p>=4;
    ($p,$q)=($t,$l); END{print "  last ".substr($q,0,110)."\n"}' "$out/$1.log"
}
wipe_dd() { rm -rf "${root:?}/ios/build/DerivedData"; }
moves=0
fresh() { # what a new checkout does to the sources: new inodes, new times
  local d kept
  for d in ios/Packages/EvenerKit/Sources ios/Packages/EvenerUI/Sources ios/Packages/EvenerUI/Tests ios/App ios/ShareExtension ios/ShareTests ios/UITests ios/Config; do
    moves=$((moves + 1)); kept=$root/ios/build/old/$moves
    mv "$root/$d" "$kept"; cp -R "$kept" "$root/$d"
  done
}
size() { echo "SIZE $1 $(du -sm "$2" | cut -f1)MB compressed=$(gtar -cf - -C "$(dirname "$2")" "$(basename "$2")" | zstd -T0 -q | wc -c)"; }
core=$kit/Sources/EvenerCore/Board/BoardStore.swift
ui=$root/ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardIndex.swift
body() { printf '\nprivate func probeBody%s() -> Int { %s }\n' "$2" "$2" >>"$1"; }
simx=(xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug
  -onlyUsePackageVersionsFromResolvedFile -derivedDataPath "$dd" -showBuildTimingSummary
  COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO)
arcx=(xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release
  -destination generic/platform=iOS -onlyUsePackageVersionsFromResolvedFile
  -derivedDataPath "$dd" CODE_SIGNING_ALLOWED=NO)
caching=(COMPILATION_CACHE_ENABLE_CACHING=YES "COMPILATION_CACHE_CAS_PATH=$cas" COMPILATION_CACHE_KEEP_CAS_DIRECTORY=YES COMPILATION_CACHE_ENABLE_DIAGNOSTIC_REMARKS=YES)
device() { xcrun simctl create probe com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1; }
sampler() {
  while :; do
    echo "$(date +%H:%M:%S) load $(sysctl -n vm.loadavg) swap $(sysctl -n vm.swapusage | cut -d' ' -f7)"
    top -l 2 -s 2 -n 7 -o cpu -stats command,cpu,mem,time | tail -7
    sleep 7
  done
}
session="-only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine"
views="-only-testing:EvenerShareTests -only-testing:EvenerViewTests"

variant=${1#sim-}
case "$1" in
sim-cas)
  d=(-destination "platform=iOS Simulator,id=$(device)")
  phase cold "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing; size cas "$cas"
  wipe_dd; fresh; phase replay "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  body "$ui" 1; wipe_dd; fresh; phase ui-body "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  body "$core" 1; wipe_dd; fresh; phase core-body "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  ;;
archive-cas)
  a=(archive -archivePath ios/build/Evener.xcarchive)
  phase cold "${arcx[@]}" "${caching[@]}" "${a[@]}"; size cas "$cas"
  wipe_dd; fresh; phase replay "${arcx[@]}" "${caching[@]}" "${a[@]}"
  body "$ui" 1; wipe_dd; fresh; phase ui-body "${arcx[@]}" "${caching[@]}" "${a[@]}"
  body "$core" 1; wipe_dd; fresh; phase core-body "${arcx[@]}" "${caching[@]}" "${a[@]}"
  ;;
sim-*)
  udid=$(device); destination="platform=iOS Simulator,id=$udid"
  caches() { ls -la ~/Library/Developer/CoreSimulator/Caches/dyld/*/ /Library/Developer/CoreSimulator/Caches/dyld/*/ 2>&1 | head -20; du -sm ~/Library/Developer/CoreSimulator/Caches /Library/Developer/CoreSimulator/Caches 2>/dev/null; }
  echo "== dyld caches before"; caches
  phase build "${simx[@]}" -destination "$destination" build-for-testing
  run=$(ls "$dd"/Build/Products/*.xctestrun)
  echo "== run file"; plutil -p "$run" | grep -iE 'coverage|lifetime|capture|diagnos|localiz|parallel|timeout' | sort | uniq -c
  tests=$session; case "$variant" in *-views) tests=$views ;; esac
  extra=()
  case "$variant" in
  quiet-*)
    extra=(-collect-test-diagnostics never -enableCodeCoverage NO)
    python3 - "$run" <<'P'
import plistlib, sys
p = sys.argv[1]; d = plistlib.load(open(p, "rb"))
for c in d.get("TestConfigurations", []):
    for t in c.get("TestTargets", []):
        t["PreferredScreenCaptureFormat"] = "screenshots"; t["SystemAttachmentLifetime"] = "keepNever"
plistlib.dump(d, open(p, "wb"))
P
    ;;
  dyld-*) phase dyld xcrun simctl runtime dyld_shared_cache update com.apple.CoreSimulator.SimRuntime.iOS-27-1; cat "$out/dyld.log"; echo "== dyld caches after update"; caches ;;
  esac
  sampler >"$out/sample.log" 2>&1 & sampling=$!
  case "$variant" in
  unwaited-*) xcrun simctl boot "$udid" ;;
  *) phase boot xcrun simctl bootstatus "$udid" -b; gaps boot ;;
  esac
  case "$variant" in
  settled-*)
    t=$(date +%s)
    for _ in $(seq 1 60); do
      idle=$(top -l 2 -s 2 -n 0 | grep 'CPU usage' | tail -1 | sed -E 's/.* ([0-9]+)\.[0-9]+% idle.*/\1/')
      echo "  idle $idle% after $(( $(date +%s) - t ))s"; [ "${idle:-0}" -ge 60 ] && break; sleep 3
    done ;;
  esac
  ( for _ in $(seq 1 30); do sleep 2; pid=$(pgrep -x xcodebuild | head -1); [ -n "$pid" ] && break; done
    sleep 25; echo "== xcodebuild after 25 s"; sample "$pid" 2 2>/dev/null | sed -n '/Call graph/,/Total number/p' | grep -vE '^ *$' | cut -c1-150 | head -45 ) >"$out/stack.log" 2>&1 &
  # shellcheck disable=SC2086
  phase test xcodebuild -xctestrun "$run" -destination "$destination" -resultBundlePath ios/build/results/t.xcresult -parallel-testing-enabled NO ${extra[@]+"${extra[@]}"} $tests test-without-building
  gaps test
  phase delete xcrun simctl delete "$udid"
  kill "$sampling"
  echo "== dyld caches after"; caches
  cat "$out/stack.log"
  echo "== samples"; cut -c1-90 "$out/sample.log" | head -420
  ;;
esac
