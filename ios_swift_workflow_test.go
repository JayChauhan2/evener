package evener_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

const iosSwiftWorkflowPath = ".github/workflows/ios-swift.yml"

type iosLaneLists struct {
	EveryLane  []string            `json:"every_lane"`
	NoLane     []string            `json:"no_lane"`
	SavedBuild []string            `json:"saved_build"`
	AppSources []string            `json:"app_sources"`
	Lanes      map[string][]string `json:"lanes"`
}

func readIOSLaneLists(t *testing.T) iosLaneLists {
	t.Helper()
	data, err := os.ReadFile("ios/ci-lanes.json")
	if err != nil {
		t.Fatal(err)
	}
	var lists iosLaneLists
	if err := json.Unmarshal(data, &lists); err != nil {
		t.Fatal(err)
	}
	if len(lists.Lanes) == 0 {
		t.Fatal("ios/ci-lanes.json lists no lanes")
	}
	return lists
}

// The path filter decides whether the workflow starts at all, so a path a lane
// reads and the filter leaves out is a change nothing checks. An entry whose
// path is gone covers nothing: what replaced it needs the entry.
func TestIOSLaneInputsStartTheWorkflow(t *testing.T) {
	workflow := readWorkflow(t, iosSwiftWorkflowPath)
	filter := workflow.On.PullRequest.Paths
	if !slices.Equal(filter, workflow.On.Push.Paths) {
		t.Errorf("push paths %v differ from pull_request paths %v", workflow.On.Push.Paths, filter)
	}
	lists := readIOSLaneLists(t)
	entries := slices.Concat(lists.EveryLane, lists.NoLane, lists.SavedBuild, lists.AppSources)
	for _, reads := range lists.Lanes {
		entries = append(entries, reads...)
	}
	for _, entry := range entries {
		if entry == "app_sources" || entry == "saved_build" {
			continue
		}
		info, err := os.Stat(entry)
		if err != nil || info.IsDir() != strings.HasSuffix(entry, "/") {
			t.Errorf("ios/ci-lanes.json names %s, which is not there as written", entry)
		}
		started := slices.ContainsFunc(filter, func(pattern string) bool {
			dir, tree := strings.CutSuffix(pattern, "**")
			return pattern == entry || tree && strings.HasPrefix(entry, dir)
		})
		if !started {
			t.Errorf("a lane reads %s, and no path filter starts the workflow for it", entry)
		}
	}
}

// skippedIOSLanes runs the shipped script over a change.
func skippedIOSLanes(t *testing.T, skip string, changed ...string) []string {
	t.Helper()
	cmd := exec.Command("ios/scripts/ci-lanes.py", "--skip", skip)
	var stdin strings.Builder
	for _, path := range changed {
		stdin.WriteString(path + "\x00")
	}
	cmd.Stdin = strings.NewReader(stdin.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci-lanes.py: %v", err)
	}
	return parseSkippedIOSLanes(t, string(out))
}

// parseSkippedIOSLanes reads the skip line of what ci-lanes.py prints.
func parseSkippedIOSLanes(t *testing.T, out string) []string {
	t.Helper()
	line, _, _ := strings.Cut(out, "\n")
	var skipped []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "skip=")), &skipped); err != nil {
		t.Fatalf("ci-lanes.py printed %q: %v", line, err)
	}
	slices.Sort(skipped)
	return skipped
}

func TestIOSLanesRunForWhatTheyRead(t *testing.T) {
	all := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	for _, c := range []struct {
		name    string
		changed []string
		run     []string
	}{
		{"kit source", []string{"ios/Packages/EvenerKit/Sources/EvenerCore/Board/Board.swift"}, []string{"archive", "kit", "pairing", "simulator"}},
		{"kit test", []string{"ios/Packages/EvenerKit/Tests/AppWireTests/New.swift"}, []string{"kit", "pairing"}},
		{"view", []string{"ios/Packages/EvenerUI/Sources/EvenerUI/New.swift"}, []string{"archive", "simulator"}},
		{"view test", []string{"ios/Packages/EvenerUI/Tests/EvenerViewTests/New.swift"}, []string{"simulator"}},
		{"recorded frames the kit tests read", []string{"appwire-client/typescript/fixtures/basic-turn.jsonl"}, []string{"kit"}},
		{"how a saved build is restored", []string{"ios/scripts/saved-build.sh"}, []string{"archive", "kit", "pairing", "simulator"}},
		{"project", []string{"ios/project.yml"}, []string{"archive", "distribution", "simulator"}},
		{"release notes", []string{"ios/TestFlight.txt", "ios/README.md"}, nil},
		{"hub source", []string{"cmd/evener-hub/main.go"}, nil},
		{"hub source beside a view", []string{"cmd/evener-hub/main.go", "ios/App/EvenerApp.swift"}, []string{"archive", "pairing", "simulator"}},
		{"hub source beside release notes", []string{"cmd/evener-hub/main.go", "ios/README.md"}, []string{"pairing"}},
		{"hub source the kit tests read", []string{"internal/apptranscript/apptranscript.go"}, []string{"kit", "pairing"}},
		{"one path among many", []string{"ios/TestFlight.txt", "ios/fastlane/Fastfile", "ios/README.md"}, []string{"distribution"}},
		{"nothing", nil, all},
		{"the workflow", []string{iosSwiftWorkflowPath}, all},
		{"a file no list holds", []string{"ios/NewDirectory/New.swift"}, all},
		{"a file no list holds beside one that some do", []string{"ios/README.md", "ios/New.swift"}, all},
	} {
		t.Run(c.name, func(t *testing.T) {
			var want []string
			for _, lane := range all {
				if !slices.Contains(c.run, lane) {
					want = append(want, lane)
				}
			}
			if got := skippedIOSLanes(t, "each", c.changed...); !slices.Equal(got, want) {
				t.Errorf("skipped %v, want %v", got, want)
			}
			if len(c.run) > 0 {
				want = nil
			}
			if got := skippedIOSLanes(t, "all", c.changed...); !slices.Equal(got, want) {
				t.Errorf("all or none: skipped %v, want %v", got, want)
			}
		})
	}
}

// Runs the shipped step in the checkouts it gets: a pull request's merge
// commit, and a merge group whose base is further back than the checkout goes.
// The change it computes has to hold every path, or a lane goes unrun.
func TestIOSChangesJobReadsTheWholeChange(t *testing.T) {
	var step githubActionStep
	for _, candidate := range readWorkflow(t, iosSwiftWorkflowPath).Jobs["changes"].Steps {
		if candidate.ID == "lanes" {
			step = candidate
		}
	}
	if want := "${{ github.event.merge_group.base_sha }}"; step.Env["QUEUE_BASE"] != want || len(step.Env) != 1 {
		t.Fatalf("the lanes step's env = %v, want QUEUE_BASE = %q alone", step.Env, want)
	}

	origin := t.TempDir()
	gittest.Run(t, origin, "init", "-q", "-b", "main")
	commit := func(paths ...string) string {
		t.Helper()
		for _, path := range paths {
			full := filepath.Join(origin, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, full, []byte(path), 0o644)
		}
		gittest.Run(t, origin, "add", "-A")
		gittest.Run(t, origin, "commit", "-q", "-m", "change")
		return gittest.Run(t, origin, "rev-parse", "HEAD")
	}
	for _, path := range []string{"ios/ci-lanes.json", "ios/scripts/ci-lanes.py"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(origin, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, full, data, 0o755)
	}
	base := commit("base.txt")
	view, fixture := "ios/App/A view.swift", "agent/testdata/toolwire/new.json"

	gittest.Run(t, origin, "checkout", "-q", "-b", "pr")
	commit("README.md", view)
	commit(fixture)
	gittest.Run(t, origin, "checkout", "-q", "main")
	// What main gained since is not part of the pull request.
	commit("ios/fastlane/Fastfile")
	gittest.Run(t, origin, "checkout", "-q", "-b", "merge")
	gittest.Run(t, origin, "merge", "-q", "--no-ff", "-m", "merge the pull request", "pr")

	gittest.Run(t, origin, "checkout", "-q", "-b", "queue", base)
	commit("README.md", view)
	commit(fixture)
	commit("docs/guide.md")
	gittest.Run(t, origin, "checkout", "-q", "-b", "queue-docs", base)
	commit("README.md")
	commit("docs/guide.md")

	all := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	for _, c := range []struct {
		name, branch, queueBase string
		want                    []string
	}{
		{"pull request", "merge", "", []string{"distribution"}},
		{"merge group that affects some lanes", "queue", base, nil},
		{"merge group that affects none", "queue-docs", base, all},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			repo, output := filepath.Join(dir, "repo"), filepath.Join(dir, "output")
			gittest.Run(t, dir, "clone", "-q", "--depth=2", "--branch", c.branch, "file://"+origin, repo)
			cmd := exec.Command("bash", "-e", "-c", step.Run)
			cmd.Dir = repo
			cmd.Env = append(gittest.Env(), "QUEUE_BASE="+c.queueBase, "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the lanes step: %v\n%s", err, out)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if got := parseSkippedIOSLanes(t, string(data)); !slices.Equal(got, c.want) {
				t.Errorf("skipped %v, want %v", got, c.want)
			}
		})
	}
}

// A lane that runs none of its checks succeeds. The kit's sparse checkout is
// what makes a test that reads an unlisted path fail.
func TestIOSLanesRunTheirChecks(t *testing.T) {
	jobs := readWorkflow(t, iosSwiftWorkflowPath).Jobs
	for lane, scripts := range map[string][]string{
		"distribution": {"scripts/test-ios-distribution.rb", "ios/scripts/build-design-boards.py --check"},
		"kit":          {"ios/scripts/test-kit.sh"},
		"pairing":      {"ios/scripts/test-live.sh"},
		"archive":      {"ios/scripts/archive-release.sh"},
		"simulator":    {"ios/scripts/test-ci-simulator.sh"},
	} {
		for _, script := range scripts {
			if !slices.ContainsFunc(jobs[lane].Steps, func(step githubActionStep) bool {
				return step.If == "" && strings.Contains(step.Run, script)
			}) {
				t.Errorf("no step of the %s lane always runs %s", lane, script)
			}
		}
	}
	if got, want := jobs["kit"].Steps[0].With["sparse-checkout"], "${{ needs.changes.outputs.kit-reads }}"; got != want {
		t.Errorf("the kit lane checks out %v, want %s", got, want)
	}
}

// A lane outside the lists is never skipped and never reported, one the lists
// name and the workflow lacks is reported and never run, and one that
// qualification does not need can fail without failing the check.
func TestIOSQualificationCoversEveryLane(t *testing.T) {
	workflow := readWorkflow(t, iosSwiftWorkflowPath)
	lanes := slices.Sorted(maps.Keys(readIOSLaneLists(t).Lanes))
	jobs := slices.Sorted(maps.Keys(workflow.Jobs))
	if want := slices.Sorted(slices.Values(append([]string{"changes", "qualification"}, lanes...))); !slices.Equal(jobs, want) {
		t.Errorf("jobs = %v, want %v", jobs, want)
	}
	for _, lane := range lanes {
		if want := "${{ !cancelled() && !contains(fromJSON(needs.changes.outputs.skip || '[]'), '" + lane + "') }}"; workflow.Jobs[lane].If != want {
			t.Errorf("%s if = %q, want %q", lane, workflow.Jobs[lane].If, want)
		}
	}
	qualification := workflow.Jobs["qualification"]
	if qualification.If != "${{ always() }}" {
		t.Errorf("qualification if = %q, so a failed lane can leave it skipped, which passes", qualification.If)
	}
	var needs []string
	list, _ := qualification.Needs.([]any)
	for _, need := range list {
		name, _ := need.(string)
		needs = append(needs, name)
	}
	slices.Sort(needs)
	if want := slices.Sorted(slices.Values(append([]string{"changes"}, lanes...))); !slices.Equal(needs, want) {
		t.Errorf("qualification needs %v, want %v", needs, want)
	}
	if ci := readWorkflow(t, ".github/workflows/ci.yml"); workflow.Env["REQUIRE_LANES"] != ci.Env["REQUIRE_LANES"] {
		t.Error("REQUIRE_LANES differs from ci.yml's")
	}

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	if len(qualification.Steps) != 1 || qualification.Steps[0].Env["RESULTS"] != "${{ toJSON(needs) }}" {
		t.Fatalf("qualification's steps = %+v, want one that reads every lane's result", qualification.Steps)
	}
	passes := func(changes, skip string, results map[string]string) bool {
		needs := map[string]any{"changes": map[string]any{"result": changes, "outputs": map[string]string{"skip": skip}}}
		for lane, result := range results {
			needs[lane] = map[string]any{"result": result}
		}
		data, err := json.Marshal(needs)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-e", "-c", qualification.Steps[0].Run)
		cmd.Env = append(os.Environ(), "RESULTS="+string(data), "REQUIRE_LANES="+workflow.Env["REQUIRE_LANES"])
		return cmd.Run() == nil
	}
	for _, c := range []struct {
		name, changes, skip, kit, archive string
		want                              bool
	}{
		{"both pass", "success", "[]", "success", "success", true},
		{"the change skips one", "success", `["archive"]`, "success", "skipped", true},
		{"one fails", "success", `["archive"]`, "failure", "skipped", false},
		{"one is skipped unnamed", "success", `["kit"]`, "skipped", "skipped", false},
		{"one is cancelled", "success", "[]", "cancelled", "success", false},
		{"changes names none", "success", "", "success", "skipped", false},
		{"changes fails", "failure", `["archive"]`, "success", "skipped", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := passes(c.changes, c.skip, map[string]string{"kit": c.kit, "archive": c.archive}); got != c.want {
				t.Errorf("qualification passes = %t, want %t", got, c.want)
			}
		})
	}
}

// A lane may start from a saved build only if losing it costs time alone, and
// only a push to main, which starts from none, may save one.
func TestIOSSavedBuildsCannotFailALane(t *testing.T) {
	restored, saved := map[string]bool{}, map[string]string{}
	for lane, job := range readCacheWorkflow(t, iosSwiftWorkflowPath) {
		for _, step := range job.Steps {
			switch {
			case strings.Contains(step.Run, "saved-build.sh restore"):
				restored[job.Env["SAVED_BUILD"]] = true
				if step.If != "github.event_name != 'push'" || !step.ContinueOnError {
					t.Errorf("%s: restores if %q, continue-on-error %v", lane, step.If, step.ContinueOnError)
				}
			case strings.Contains(step.Run, "saved-build.sh pack"):
				kind := job.Env["SAVED_BUILD"]
				if saved[kind] != "" {
					t.Errorf("%s and %s both save %s", lane, saved[kind], kind)
				}
				saved[kind] = lane
				if step.If != "env.SAVES == 'true'" || !strings.HasPrefix(job.Env["SAVES"], "${{ github.event_name == 'push' ") || !step.ContinueOnError {
					t.Errorf("%s: saves if %q, with SAVES = %q, continue-on-error %v", lane, step.If, job.Env["SAVES"], step.ContinueOnError)
				}
			}
		}
	}
	for kind := range restored {
		if saved[kind] == "" {
			t.Errorf("no lane saves %q", kind)
		}
	}
	if len(restored) != 3 {
		t.Errorf("lanes restore %v, want the kit's, the simulator's and the archive's builds", restored)
	}
}

// savedBuildCheckout is a repository root holding the shipped scripts and one
// package source, with stubs for gh and xcodebuild. gh answers as GitHub
// does: it lists runs by the branch and event asked for, and an artifact zip
// is whatever the test put in artifacts/ID.zip.
func savedBuildCheckout(t *testing.T, artifacts string) (root string, run func(args ...string) (string, error)) {
	t.Helper()
	root = t.TempDir()
	for _, name := range []string{"saved-build.sh", "build-tree.py"} {
		data, err := os.ReadFile("ios/scripts/" + name)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(root, "ios", "scripts", name), data, 0o755)
	}
	writeTestFile(t, filepath.Join(root, "ios", "Packages", "EvenerKit", "Sources", "same.swift"), []byte("1"), 0o644)
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "xcodebuild"), []byte("#!/bin/sh\necho 'Xcode 1'\necho 'Build version 1A1'\n"), 0o755)
	writeTestFile(t, filepath.Join(bin, "gh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
filter=.
[ "${3:-}" = --jq ] && filter="$4"
runs='{"workflow_runs":[{"id":9,"event":"pull_request","head_branch":"main"},{"id":8,"event":"push","head_branch":"other"},{"id":3,"event":"push","head_branch":"main"},{"id":2,"event":"push","head_branch":"main"},{"id":1,"event":"push","head_branch":"main"}]}'
case "$2" in
  */workflows/ios-swift.yml/runs\?*) jq -r "$filter" <<<"$runs" ;;
  */runs/*/artifacts\?name=ios-build-*-image-xcode-1A1)
    id="${2#*/runs/}"; id="${id%%/*}"
    [ -e "$ARTIFACTS/$id.zip" ] && list="[{\"id\":$id,\"expired\":false}]" || list='[{"id":7,"expired":true}]'
    jq -r "$filter" <<<"{\"artifacts\":$list}" ;;
  */artifacts/*/zip) id="${2%/zip}"; cat "$ARTIFACTS/${id##*/}.zip" ;;
  *) echo "unexpected call: $*" >&2; exit 1 ;;
esac
`), 0o755)
	run = func(args ...string) (string, error) {
		cmd := exec.Command("ios/scripts/saved-build.sh", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"ARTIFACTS="+artifacts, "ImageVersion=image", "GITHUB_REPOSITORY=owner/repo")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Logf("saved-build.sh %v: %v\n%s%s", args, err, out, stderr.String())
		}
		return string(out), err
	}
	return root, run
}

func zipSavedBuild(t *testing.T, tarPath, zipPath string) {
	t.Helper()
	data, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	entry, err := archive.Create("saved-build.tar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, zipPath, buffer.Bytes(), 0o644)
}

func TestIOSSavedBuildReachesALaterCheckout(t *testing.T) {
	for _, tool := range []string{"jq", "unzip", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
	for kind, path := range map[string]string{
		"kit":       "ios/Packages/EvenerKit/.build",
		"simulator": "ios/build/CompilationCache",
		"archive":   "ios/build/CompilationCache",
	} {
		t.Run(kind, func(t *testing.T) {
			artifacts := t.TempDir()
			// Newest first, GitHub lists 9 and 8, which are not pushes to main.
			// 3 saved nothing, and 1 is older than 2.
			for run, content := range map[string]string{"9": "pull request", "8": "branch", "2": "newest", "1": "older"} {
				root, command := savedBuildCheckout(t, artifacts)
				writeTestFile(t, filepath.Join(root, path, "output"), []byte(content), 0o644)
				built := time.Unix(1_700_000_000, 123_456_000)
				if err := os.Chtimes(filepath.Join(root, "ios", "Packages", "EvenerKit", "Sources", "same.swift"), built, built); err != nil {
					t.Fatal(err)
				}
				out, err := command("pack", kind)
				if err != nil {
					t.Fatal(err)
				}
				if want := "name=ios-build-" + kind + "-image-xcode-1A1\n"; out != want {
					t.Fatalf("pack printed %q, want %q", out, want)
				}
				zipSavedBuild(t, filepath.Join(root, "ios", "build", "saved-build.tar"), filepath.Join(artifacts, run+".zip"))
			}
			root, command := savedBuildCheckout(t, artifacts)
			if _, err := command("restore", kind); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(root, path, "output")); err != nil || string(got) != "newest" {
				t.Errorf("restored %q, %v, want the newest build a push to main saved", got, err)
			}
			info, err := os.Stat(filepath.Join(root, "ios", "Packages", "EvenerKit", "Sources", "same.swift"))
			if err != nil {
				t.Fatal(err)
			}
			if dated := info.ModTime().Equal(time.Unix(1_700_000_000, 123_456_000)); dated != (kind == "kit") {
				t.Errorf("the unchanged source has its recorded time: %v, want that for the kit alone", dated)
			}

			// The newest is cut short: nothing of it may be left to build on.
			whole, err := os.ReadFile(filepath.Join(artifacts, "2.zip"))
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(artifacts, "2.zip"), whole[:len(whole)/2], 0o644)
			root, command = savedBuildCheckout(t, artifacts)
			if _, err := command("restore", kind); err == nil {
				t.Error("restored half an artifact")
			}
			if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
				t.Errorf("a failed restore left %s: %v", path, err)
			}

			root, command = savedBuildCheckout(t, t.TempDir())
			if _, err := command("restore", kind); err != nil {
				t.Errorf("restore without a saved build: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
				t.Errorf("restored %s from nothing: %v", path, err)
			}
		})
	}
}

// What a build tool sees after restore: the recorded time on everything that
// is as it was, and the checkout's own later time on everything else.
func TestIOSBuildTreeRestoresTimesOfUnchangedSources(t *testing.T) {
	record := filepath.Join(t.TempDir(), "sources.json")
	command := func(mode, root string) {
		t.Helper()
		if out, err := exec.Command("ios/scripts/build-tree.py", mode, record, root).CombinedOutput(); err != nil {
			t.Fatalf("build-tree.py %s: %v\n%s", mode, err, out)
		}
	}
	// checkout writes the files and dates the whole tree.
	checkout := func(files map[string]string, at time.Time) string {
		t.Helper()
		root := t.TempDir()
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("same.swift", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.Type()&fs.ModeSymlink != 0 {
				return err
			}
			return os.Chtimes(path, at, at)
		})
		if err != nil {
			t.Fatal(err)
		}
		return root
	}

	// A fraction of a second must survive: the tools compare it.
	built := time.Unix(1_700_000_000, 123_456_000)
	later := built.Add(48 * time.Hour)
	command("record", checkout(map[string]string{
		"same.swift":         "1",
		"changed.swift":      "1",
		"kept/same.swift":    "1",
		"grown/same.swift":   "1",
		"shrunk/same.swift":  "1",
		"shrunk/gone.swift":  "1",
		"build/output.o":     "1",
		"kept/.build/output": "1",
	}, built))
	root := checkout(map[string]string{
		"same.swift":         "1",
		"changed.swift":      "2",
		"kept/same.swift":    "1",
		"grown/same.swift":   "1",
		"grown/new.swift":    "1",
		"shrunk/same.swift":  "1",
		"build/output.o":     "1",
		"kept/.build/output": "1",
	}, later)
	command("restore", root)
	for path, want := range map[string]time.Time{
		"same.swift":         built,
		"kept":               built,
		"kept/same.swift":    built,
		"grown/same.swift":   built,
		"shrunk/same.swift":  built,
		"changed.swift":      later,
		"grown":              later,
		"grown/new.swift":    later,
		"shrunk":             later,
		"build/output.o":     later,
		"kept/.build/output": later,
	} {
		info, err := os.Stat(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(want) {
			t.Errorf("%s is dated %v, want %v", path, info.ModTime(), want)
		}
	}
}
