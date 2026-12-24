#!/usr/bin/env bash
# Temporary measurements; removed before this branch is handed over.
set -uo pipefail
dd=$PWD/ios/build/DerivedData; mkdir -p ios/build/logs
arcx=(xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release
  -destination generic/platform=iOS -onlyUsePackageVersionsFromResolvedFile
  -derivedDataPath "$dd" CODE_SIGNING_ALLOWED=NO)
once() { # name settings...
  local n=$1 t; shift; t=$(date +%s)
  "${arcx[@]}" "$@" -resultBundlePath "ios/build/$n.xcresult" archive -archivePath "ios/build/$n.xcarchive" >"ios/build/logs/$n.log" 2>&1
  echo "PHASE $n rc=$? $(( $(date +%s) - t ))s"; grep -E 'error:' "ios/build/logs/$n.log" | head -5
  xcrun xcresulttool get log --path "ios/build/$n.xcresult" --type build --compact | python3 ios/tasks.py
  echo "bundle: $(ios/scripts/check-distribution-bundles.sh "ios/build/$n.xcarchive/Products/Applications/Evener.app" >/dev/null 2>&1 && echo ok || echo failed) $(du -sm "ios/build/$n.xcarchive" | cut -f1)MB"
}
case "$1" in
base) "${arcx[@]}" -showBuildSettings 2>/dev/null | grep -E 'SWIFT_COMPILATION_MODE|SWIFT_OPT|DEBUG_INFORMATION|ONLY_ACTIVE|ENABLE_TESTAB|SWIFT_WHOLE|SWIFT_USE_INTEGRATED|EAGER_LINKING| ARCHS |VALIDATE_PRODUCT|LLVM_LTO|DEAD_CODE|STRIP_|SWIFT_ENABLE_BATCH|EXPLICIT_MODULES' | sort | uniq -c
  once base ;;
singlefile) once singlefile SWIFT_COMPILATION_MODE=singlefile ;;
onone) once onone SWIFT_COMPILATION_MODE=singlefile SWIFT_OPTIMIZATION_LEVEL=-Onone ;;
nodsym) once nodsym DEBUG_INFORMATION_FORMAT=dwarf GCC_GENERATE_DEBUGGING_SYMBOLS=NO ;;
esac
