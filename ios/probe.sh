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
build)
  xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 \
    -onlyUsePackageVersionsFromResolvedFile -derivedDataPath "$dd" COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO \
    build-for-testing >"$out/build.log" 2>&1 || { tail -20 "$out/build.log"; exit 1; }
  time gtar -C "$dd/Build" -I 'zstd -T0' -cf ios/build/products.tar.zst Products; ls -la ios/build/products.tar.zst
  ;;
sim-*)
  variant=${1#sim-}
  mkdir -p "$dd/Build"; gtar -C "$dd/Build" -I zstd -xf ios/build/products.tar.zst
  run=$(ls "$dd"/Build/Products/*.xctestrun)
  tests="-only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine"
  case "$variant" in *views*) tests="-only-testing:EvenerShareTests -only-testing:EvenerViewTests" ;; esac
  runtime=$(xcrun simctl list runtimes -j | python3 -c 'import json,sys; print([r["runtimeRoot"] for r in json.load(sys.stdin)["runtimes"] if r["identifier"].endswith("iOS-27-1")][0])')
  new() { xcrun simctl create probe com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1; }
  data() { echo "$HOME/Library/Developer/CoreSimulator/Devices/$1/data"; }
  udid=$(new); prep=$(date +%s)
  case "$variant" in
  lean*)
    # Which file launchd_sim keeps its disabled jobs in, learned from a phone
    # that is thrown away.
    scratch=$(new); xcrun simctl boot "$scratch"
    xcrun simctl spawn "$scratch" launchctl disable system/com.apple.apsd; echo "disable rc=$?"
    xcrun simctl spawn "$scratch" launchctl print-disabled system 2>&1 | head -12
    file=$(cd "$(data "$scratch")" && find . -name '*disabled*.plist' 2>/dev/null | head -1); echo "file: ${file:-none}"
    [ -n "$file" ] && plutil -p "$(data "$scratch")/$file" | head -12
    xcrun simctl shutdown "$scratch"; xcrun simctl delete "$scratch"
    if [ -n "$file" ]; then
      mkdir -p "$(dirname "$(data "$udid")/$file")"
      # shellcheck disable=SC2012
      ls "$runtime/System/Library/LaunchDaemons" | sed 's/[.]plist$//' | grep -iE 'apsd|diagnosticd|chronod|mobileasset|amsengagement|intelligence|siri|assistant|spotlight|searchd|suggest|cloudd|icloud|ckks|health|remind|calaccess|photoanalysis|mediaanalysis|duet|proactive|knowledge|biome|news|weather|homed|gamed|parsec|tips|softwareupdate|geoanalytics|triald|analytics|SubmitDiag|rtcreporting|wallet|passd|findmy|searchparty|familycircle|askpermission|screentime|ScreenTime|podcast|music|itunes|appstore|bookassetd|voicemail|translation|modelcatalog|modelmanager|generative|sharingd|donotdisturb|focus|linkd|poster' >"$out/labels"
      echo "disabling $(wc -l <"$out/labels") jobs of $(ls "$runtime/System/Library/LaunchDaemons" | wc -l)"; tr '\n' ' ' <"$out/labels"; echo
      python3 - "$out/labels" "$(data "$udid")/$file" <<'P'
import plistlib, sys
plistlib.dump({l.strip(): True for l in open(sys.argv[1]) if l.strip()}, open(sys.argv[2], "wb"))
P
    fi ;;
  esac
  echo "preparation $(( $(date +%s) - prep ))s"
  began=$(date +%s)
  ( while :; do echo "$(date +%H:%M:%S) load $(sysctl -n vm.loadavg) $(top -l 2 -s 2 -n 0 | grep 'CPU usage' | tail -1) $(sysctl -n vm.swapusage)"; sleep 20; done ) >"$out/sample.log" 2>&1 & sampling=$!
  phase boot xcrun simctl bootstatus "$udid" -b
  # shellcheck disable=SC2086
  phase test xcodebuild -xctestrun "$run" -destination "platform=iOS Simulator,id=$udid" -resultBundlePath ios/build/results/t.xcresult -parallel-testing-enabled NO $tests test-without-building
  echo "TOTAL $variant $(( $(date +%s) - began ))s"
  grep -E "Command line invocation|Running tests|Test Suite 'Selected tests' started|Test Case .*UITests.*(passed|failed)|Test run with|TEST EXECUTE|Testing started|✘" "$out/test.log" | cut -c1-140
  kill "$sampling"
  [ "$variant" = "${variant#lean}" ] || xcrun simctl spawn "$udid" launchctl print-disabled system 2>&1 | wc -l
  ps -Axo time=,rss=,comm= >"$out/ps"; echo "== processes: phone $(grep -c RuntimeRoot "$out/ps"), Mac $(grep -vc RuntimeRoot "$out/ps")"
  sort -t: -k1,1nr -k2,2nr "$out/ps" | head -30 | awk '{n=split($0,p,"/"); print $1,$2,(($0 ~ /RuntimeRoot/)?"phone":"Mac"),p[n]}'
  echo "== samples"; cat "$out/sample.log"
  ;;
esac
