"""Print the trace matrix as a step output, keeping the cells whose name matches argv[1]."""
import json, re, sys

def go(name, cache, args):
    return {"name": name, "kind": "go", "cache": cache, "run": args}

def lane(name, cache, lane_id, run, setup=""):
    return {"name": name, "kind": "lane", "cache": cache, "lane": lane_id, "run": run, "setup": setup}

tests = lambda scope: (f"LOAD_AWARE_LOAD1=0 EVENER_GATE_TIMING_TSV=/tmp/timing.tsv ROOT_FULL=1 WEB=0 make test TEST_SCOPE={scope}; s=$?; "
                       "scripts/gate/test-timing-budget.sh --check --local --measured /tmp/timing.tsv; exit $s")
root_env = "ROOT_P=4 HUB_SHARD_CONCURRENCY=4 HUB_SHARD_PARALLEL=2 CLI_SHARD_CONCURRENCY=4 CLI_SHARD_PARALLEL=2 "
agent_env = "AGENT_SHARD_CONCURRENCY=4 AGENT_SHARD_PARALLEL=3 "
web = "cmd/evener-hub/frontend"
cells = [go("named", "tests-root", "-each-test ./cmd/evener-dev ./cmd/evener-internalcheck")]
cells += [go(f"root-{k}", "tests-root", f"-each-test -part {k}/3 .") for k in range(1, 4)]
cells += [go(f"hub-{k}", "tests-root", f"-each-test -part {k}/8 ./cmd/evener-hub") for k in range(1, 9)]
cells += [go(f"evener-{k}", "tests-root", f"-each-test -part {k}/2 ./cmd/evener") for k in range(1, 3)]
cells += [go(f"agent-{k}", "tests-nonroot", f"-each-test -part {k}/8 ./agent") for k in range(1, 9)]
cells += [go("fuzz-module", "fuzz", "-each-test ./fuzz/...")]
cells += [go(f"rest-{k}", "tests-nonroot" if k % 2 else "tests-root", f"-each-test @rest-{k}/5") for k in range(1, 6)]
cells += [
    lane("web-unit", "web-unit", "web-unit", "make test-web"),
    lane("web-browser", "web-browser", "web-browser", f"npm --prefix {web} ci && make test-web-browser",
         f"npm --prefix {web} ci && (cd {web} && ./node_modules/.bin/playwright install --with-deps chromium)"),
    lane("native", "web-unit", "native", "npm ci --prefix mobile-native && make test-native check-mermaid-freshness"),
    lane("api-package", "web-unit", "api-package", "npm ci --prefix appwire-client/typescript && make test-api-package"),
    lane("fuzz", "fuzz", "fuzz", "make fuzz"),
    lane("static-build", "static-build", "static-build", "make build && make build-go && make vet && GOOS=windows make vet"),
    lane("lint-golangci", "lint-golangci", "lint-golangci", "LINT_GOCACHE=$GO_BUILD_CACHE_DIR make lint-golangci", "make tools-golangci"),
    lane("lint-tagged", "lint-tagged", "lint-tagged", "LINT_GOCACHE=$GO_BUILD_CACHE_DIR make lint-evenerfuzz lint-eval", "make tools-golangci"),
    lane("fuzz-checks", "fuzz-checks", "fuzz-checks", "make fuzz-gap-check fuzz-registry-check"),
    lane("tests-root", "tests-root", "tests-parts/root", tests("root")),
    lane("tests-nonroot", "tests-nonroot", "tests-parts/nonroot", tests("nonroot")),
    lane("hub-integration", "tests-root", "hub-integration", "make test-hub-integration"),
    lane("race-hub", "race-root-hub", "race-root-parts/hub", root_env + "make test-race RACE_SCOPE=root RACE_ROOT_PART=hub"),
    lane("race-rest", "race-root-rest", "race-root-parts/rest", root_env + "make test-race RACE_SCOPE=root RACE_ROOT_PART=rest"),
    lane("race-agent-1", "race-agent", "race-module-shards/agent-1", agent_env + "make test-race RACE_SCOPE=agent RACE_AGENT_PART=1/2"),
    lane("race-agent-2", "race-agent", "race-module-shards/agent-2", agent_env + "make test-race RACE_SCOPE=agent RACE_AGENT_PART=2/2"),
    lane("race-nonagent", "race-nonagent", "race-module-shards/nonagent", "make test-race RACE_SCOPE=nonagent"),
    {"name": "lint-repository", "kind": "plain", "cache": "lint-repository",
     "setup": "python3 -m pip install --break-system-packages \"pytest==$(awk '$1==\"pytest\" {print $2}' .tool-versions)\" && make tools-gitleaks",
     "run": "EVENER_GITLEAKS_REQUIRED=1 make -k secret-scan lint-generated lint-naming lint-gofmt lint-internal lint-prompt-eval lint-package-imports "
            "lint-js-toolchain-pins lint-repo-audit"},
]
BEFORE = "254636d9fe4bc08a143a0573803ad93df8086bee"  # without the offline tests change
agent_net = "^(TestSession_ExcludesConfiguredCredentialFromResponseEndpointArtifacts|TestUpgradeRunbookPreservesHistoryAndContinuesInFreshRoot|TestRestoreSession_PrunesRetiredCheapModelAndModelFallbacks)$"
for when, subject in (("before", BEFORE), ("after", "")):
    for mode in ("direct", "refuse", "wrong"):
        for name, cache, what in (("hub", "tests-root", "./cmd/evener-hub net-hub.txt"), ("agent", "tests-nonroot", f"./agent {agent_net}"), ("install", "tests-root", ". ^TestInstallTarget$")):
            cells.append({"name": f"net-{when}-{mode}-{name}", "kind": "net", "cache": cache, "net": f"{mode} {what}", "subject": subject})
# The lanes' own commands, whose exit code is the job's: the new commit with
# made-up provider settings, and the commit before it as CI runs it, which the
# guard must fail.
OLD = "76451fe2fdaaa173939150d483ad86b119a34f7d"
for name in ("tests-root", "tests-nonroot", "hub-integration", "race-hub", "race-rest", "race-agent-1", "race-agent-2"):
    base = next(c for c in cells if c["name"] == name)
    cells.append(base | {"name": f"keys-{name}", "kind": "keys", "keys": "1"})
base = next(c for c in cells if c["name"] == "tests-nonroot")
cells.append(base | {"name": "keys-old-tests-nonroot", "kind": "keys", "keys": "0", "subject": OLD})
# Every traced lane with what each program opened; the lane's exit code is the job's.
for base in [c for c in cells if c["kind"] == "lane"]:
    cells.append(base | {"name": f"runner-{base['name']}", "kind": "runner"})
if __name__ == "__main__":
    print("cells=" + json.dumps([c for c in cells if re.search(sys.argv[1], c["name"])]))
