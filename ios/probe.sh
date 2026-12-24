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
  dir() { echo "$HOME/Library/Developer/CoreSimulator/Devices/$1"; }
  sampler() { while :; do echo "$(date +%H:%M:%S) load $(sysctl -n vm.loadavg) $(top -l 2 -s 2 -n 0 | grep 'CPU usage' | tail -1)"; sleep 20; done; }
  labels() { find "$runtime/System/Library/LaunchDaemons" -name '*.plist' -exec basename {} .plist \; | grep -iE 'apsd|diagnosticd|chronod|mobileasset|amsengagement|intelligence|siri|assistant|spotlight|searchd|suggest|cloudd|icloud|ckks|health|remind|calaccess|photoanalysis|mediaanalysis|duet|proactive|knowledge|biome|news|weather|homed|gamed|parsec|tips|softwareupdate|geoanalytics|triald|analytics|SubmitDiag|rtcreporting|wallet|passd|findmy|searchparty|familycircle|askpermission|screentime|podcast|music|itunes|appstore|bookassetd|voicemail|translation|modelcatalog|modelmanager|generative|donotdisturb|poster'; }
  suite() { # name device
    local t
    t=$(date +%s)
    # shellcheck disable=SC2086
    phase "$1" xcodebuild -xctestrun "$run" -destination "platform=iOS Simulator,id=$2" -resultBundlePath "ios/build/results/$1.xcresult" -parallel-testing-enabled NO $tests test-without-building
    echo "  $1 began $(date -r "$t" +%H:%M:%S)"
    grep -E "Command line invocation|Running tests|Test Suite 'Selected tests' started|Test Case .*UITests.*(passed|failed)|Test run with|TEST EXECUTE|✘" "$out/$1.log" | cut -c1-140
  }
  top_users() {
    ps -Axo time=,rss=,comm= >"$out/ps"; echo "== processes: phone $(grep -c RuntimeRoot "$out/ps"), Mac $(grep -vc RuntimeRoot "$out/ps")"
    sort -t: -k1,1nr -k2,2nr "$out/ps" | head -25 | awk '{n=split($0,p,"/"); print $1,$2,(($0 ~ /RuntimeRoot/)?"phone":"Mac"),p[n]}'
  }
  sampler >"$out/sample.log" 2>&1 & sampling=$!
  udid=$(new)
  case "$variant" in
  sampled)
    phase boot xcrun simctl bootstatus "$udid" -b
    ( for at in 30 60 60; do sleep "$at"; p=$(pgrep -x xcodebuild | head -1); [ -n "$p" ] || continue
        echo "== xcodebuild at $(date +%H:%M:%S): $(ps -o time=,state=,%cpu= -p "$p")"; sample "$p" 3 -file "$out/stack" >/dev/null 2>&1
        sed -n '/^Call graph/,/^Total number/p' "$out/stack" | cut -c1-170 | head -70
      done ) >"$out/stacks" 2>&1 &
    suite test "$udid"; cat "$out/stacks"
    ps -Axo pid=,ppid=,time=,command= | grep -iE 'log stream|logger|provjob|hosted-compute|Runner' | grep -v grep | cut -c1-200 | head ;;
  self*)
    suite test "$udid"; xcrun simctl shutdown "$udid"; suite again "$udid" ;;
  disabled*)
    phase boot xcrun simctl boot "$udid"
    t=$(date +%s); n=0
    for j in $(labels); do xcrun simctl spawn "$udid" launchctl disable "system/$j" || echo "failed $j"; n=$((n + 1)); done
    echo "disabled $n jobs in $(( $(date +%s) - t ))s"
    phase shutdown xcrun simctl shutdown "$udid"
    du -sm "$(dir "$udid")"
    suite test "$udid"
    xcrun simctl spawn "$udid" launchctl print-disabled system | grep -c disabled
    xcrun simctl spawn "$udid" launchctl list | awk '$1 != "-"' | wc -l ;;
  jobs)
    xcrun simctl help boot; labels | wc -l
    touch ios/build/mark; xcrun simctl boot "$udid"; xcrun simctl spawn "$udid" launchctl disable system/com.apple.apsd; echo "rc=$?"
    xcrun simctl bootstatus "$udid" >/dev/null
    look() { find "$(dir "$udid")" -newer ios/build/mark -type f \( -ipath '*launchd*' -o -iname '*disab*' \) 2>/dev/null | head -20; grep -rl com.apple.apsd "$(dir "$udid")/data/private/var/db" "$(dir "$udid")/data/var/db" "$(dir "$udid")/device.plist" 2>/dev/null | head; }
    look; xcrun simctl shutdown "$udid"; echo "after shutdown"; look
    xcrun simctl boot "$udid"; xcrun simctl spawn "$udid" launchctl print-disabled system; xcrun simctl spawn "$udid" launchctl list | grep apsd
    xcrun simctl shutdown "$udid"; other=$(new)
    xcrun simctl boot --disabledJob=com.apple.apsd "$other"; echo "option before the device rc=$?"
    xcrun simctl spawn "$other" launchctl print-disabled system; xcrun simctl spawn "$other" launchctl list | grep apsd
    xcrun simctl shutdown "$other"; xcrun simctl boot "$other" --disabledJob=com.apple.apsd; echo "option after the device rc=$?"
    xcrun simctl spawn "$other" launchctl print-disabled system; xcrun simctl spawn "$other" launchctl list | grep apsd ;;
  settled)
    phase boot xcrun simctl bootstatus "$udid" -b
    began=$(date +%s); calm=0
    while [ $(( $(date +%s) - began )) -lt 2400 ] && [ "$calm" -lt 3 ]; do
      idle=$(top -l 2 -s 10 -n 0 | grep 'CPU usage' | tail -1 | sed -E 's/.* ([0-9.]+)% idle.*/\1/')
      if [ "${idle%.*}" -ge 50 ]; then calm=$((calm + 1)); else calm=0; fi
      sleep 10
    done
    echo "settled=$calm after $(( $(date +%s) - began ))s, idle $idle"; top_users
    phase shutdown xcrun simctl shutdown "$udid"
    gtar -C "$(dir "$udid")" -I 'zstd -T0' -cf ios/build/phone.tar.zst . ; ls -la ios/build/phone.tar.zst; du -sm "$(dir "$udid")"
    copy=$(new); time gtar -C "$(dir "$copy")" -I zstd --exclude=./device.plist -xf ios/build/phone.tar.zst
    suite test "$copy"; xcrun simctl shutdown "$copy"
    phase boot-settled xcrun simctl bootstatus "$copy" -b; suite booted "$copy" ;;
  esac
  kill "$sampling"; top_users
  echo "== samples"; cat "$out/sample.log"
  ;;
esac
