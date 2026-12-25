#!/usr/bin/env bash
# Trace one cell in the checkout at $PWD. $BIN holds the tools, $OUT the results.
set -uo pipefail
# The lanes set none of these, so the traced command must not see them.
export -n KIND LANE RUN BIN OUT
engine="$BIN/evener-dev-engine dev input-audit -json $OUT/observations.jsonl"
case "$KIND" in
go)
	args=()
	for arg in $RUN; do
		case "$arg" in
		@rest-*)
			part=${arg#@rest-}
			mapfile -t -O "${#args[@]}" args < <(
				go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}' ./... ./agent/... ./llm/... ./auth/... ./envvars/... ./invariant/... ./identifier/... ./execsupport/... |
					sed "s|^$PWD|.|" | grep -vxE '\.|\./agent|\./cmd/evener|\./cmd/evener-hub|\./cmd/evener-dev|\./cmd/evener-internalcheck' |
					sort -u | awk -v k="${part%/*}" -v n="${part#*/}" 'NR % n == k % n'
			)
			;;
		*) args+=("$arg") ;;
		esac
	done
	timeout 130m $engine "${args[@]}" > "$OUT/engine.out" 2> "$OUT/engine.err"
	;;
lane) timeout 130m $engine -lane "$LANE" bash -c "$RUN" > "$OUT/engine.out" 2> "$OUT/engine.err" ;;
runner)
	timeout 130m $engine -lane "$LANE" bash -c "$RUN" > "$OUT/engine.out" 2> "$OUT/engine.err"
	echo "trace exit $?"
	exec python3 "$BIN/dump.py" "$OUT"
	;;
plain) bash -c "$RUN" > "$OUT/engine.out" 2> "$OUT/engine.err" ;;
esac
echo "trace exit $?" | tee "$OUT/status"
[ "$KIND" = plain ] && exit 0
# The run may have changed tracked files; both judges read the tree as committed.
git status --porcelain --untracked-files=no | head -20 > "$OUT/changed-files"
"$BIN/evener-dev" dev input-audit -from "$OUT/observations.jsonl" > "$OUT/main.out" 2> "$OUT/main.err"
echo "main rules exit $?" | tee -a "$OUT/status"
"$BIN/check" check . < "$OUT/observations.jsonl" > "$OUT/package-level.tsv" 2> "$OUT/check.err"
echo "package level exit $?" | tee -a "$OUT/status"
exit 0
