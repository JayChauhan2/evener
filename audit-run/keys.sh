#!/usr/bin/env bash
# Run one lane's own command in the checkout at $PWD; its exit code is the
# job's. With KEYS=1 every provider variable holds a made-up value.
set -uo pipefail
if [ "$KEYS" = 1 ]; then
	while read -r name; do
		case "$name" in
		*_BASE_URL | *_HOST) export "$name=https://provider.test.invalid/v1" ;;
		GOOGLE_APPLICATION_CREDENTIALS) export "$name=/nonexistent/adc.json" ;;
		*) export "$name=not-a-real-value" ;;
		esac
	done < "$BIN/provider-vars.txt"
fi
export -n BIN OUT RUN KEYS
bash -c "$RUN" 2>&1 | tee "$OUT/lane.log"
code=${PIPESTATUS[0]}
echo "lane command exit $code" >> "$OUT/lane.log"
notes=$({
	grep -aE 'TestMain: tests dialed|^ *--- FAIL|^FAIL|asked for outside hosts|panic: ' "$OUT/lane.log" | sort | uniq -c | cut -c1-600 | head -30
	grep -aE '^PASS |^ok ' "$OUT/lane.log" | cut -c1-120 | tail -15
	echo "$(grep -acE '^=== RUN|"Action":"run"' "$OUT/lane.log") run lines; lane command exit $code"
} | sed 's/%/%25/g' | awk '{printf "%s%%0A", $0}')
if [ "$code" = 0 ]; then echo "::notice title=lane::$notes"; else echo "::error title=lane::$notes"; fi
exit "$code"
