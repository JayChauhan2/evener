#!/usr/bin/env bash
# Run the tests that reached outside addresses, in the checkout at $PWD, with
# the network as it is (direct), refused, or answered wrongly by a stand-in.
# NET is "MODE PACKAGE NAMES", NAMES a file of test names or a pattern.
set -uo pipefail
read -r mode pkg names <<< "$NET"
[ -f "$BIN/$names" ] && names="^($(paste -sd'|' "$BIN/$names"))\$"
go mod download 2>/dev/null
go build ./cmd/evener/... && go test -c -o "$OUT/net.test" "$pkg" || exit 0
gunzip -c llm/registry/data/models.dev.json.gz | python3 "$BIN/wrongcatalog.py" > "$OUT/catalog.json"
if [ "$mode" != direct ]; then
	python3 "$BIN/standin.py" 18099 "$OUT/standin.log" "$mode" & sleep 5
	export HTTPS_PROXY=http://127.0.0.1:18099 HTTP_PROXY=http://127.0.0.1:18099 NO_PROXY=127.0.0.1,localhost
	[ "$mode" = wrong ] && export SSL_CERT_FILE="$OUT/ca/ca.pem"
fi
short=(); case "$pkg" in ./agent*) short=(-test.short) ;; esac
(cd "$pkg" && "$OUT/net.test" "${short[@]}" -test.v -test.parallel 2 -test.timeout 40m -test.run "$names") > "$OUT/net.out" 2>&1
echo "net $NET: exit $?, $(grep -c '^--- PASS' "$OUT/net.out") passed, $(grep -c '^--- FAIL' "$OUT/net.out") failed, $(grep -c '^--- SKIP' "$OUT/net.out") skipped"
grep '^--- \(FAIL\|SKIP\)' "$OUT/net.out"
[ -f "$OUT/standin.log" ] && echo "outside requests: $(wc -l < "$OUT/standin.log")"
# Before the change only the verdicts matter.
[ "$DETAIL" = true ] && grep -n -A12 '^ *--- FAIL\|TestMain:\|outside hosts' "$OUT/net.out" | head -150
kill %1 2>/dev/null
exit 0
