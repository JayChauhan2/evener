package evener_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// ghArtifactStub stands in for gh: it logs every path asked for and answers
// from the files beside it: runs.json, artifacts-<run>.json and
// <artifact>.zip. It ignores the filters in the query, and a missing file is a
// failed call.
const ghArtifactStub = `#!/usr/bin/env bash
dir="$(dirname "$0")"
path="$2"
printf '%s\n' "$path" >> "$dir/calls"
case "$path" in
*/zip) id="${path%/zip}"; cat "$dir/${id##*/}.zip" && sleep "${GH_STUB_STALL:-0}" ;;
*/workflows/*) cat "$dir/runs.json" ;;
*) run="${path#*/runs/}"; cat "$dir/artifacts-${run%%/*}.json" ;;
esac
`

const (
	artifactRepository = "owner/repo"
	artifactName       = "go-race-agent-ubuntu24-amd64-go1.0"
)

type artifactRun struct {
	ID             int    `json:"id"`
	Event          string `json:"event"`
	HeadBranch     string `json:"head_branch"`
	Path           string `json:"path"`
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	artifacts []runArtifact
}

type runArtifact struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Expired bool   `json:"expired"`
	zip     []byte
}

// mainPush is a run of ci.yml that a push to main started.
func mainPush(id int, artifacts ...runArtifact) artifactRun {
	run := artifactRun{ID: id, Event: "push", HeadBranch: "main", Path: ".github/workflows/ci.yml", artifacts: artifacts}
	run.HeadRepository.FullName = artifactRepository
	return run
}

// actionStep is one shipped step of a composite action.
func actionStep(t *testing.T, path, name string) cacheWorkflowStep {
	t.Helper()
	steps := readActionSteps(t, path)
	i := slices.IndexFunc(steps, func(step cacheWorkflowStep) bool { return step.Name == name })
	if i == -1 {
		t.Fatalf("%s has no step %q", path, name)
	}
	return steps[i]
}

// packedCache is the archive the shipped pack step makes of a build cache that
// holds one file.
func packedCache(t *testing.T, content string, used time.Time) []byte {
	t.Helper()
	cache, packed := t.TempDir(), filepath.Join(t.TempDir(), "go-build-cache.tar.zst")
	entry := filepath.Join(cache, "ab", "entry-d")
	if err := os.Mkdir(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(entry, used, used); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", actionStep(t, ".github/actions/go-cache-save/action.yml", "Pack the Go build cache").Run)
	cmd.Env = append(os.Environ(), "GO_BUILD_CACHE_DIR="+cache, "PACKED="+packed)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("packing: %v\n%s", err, out)
	}
	data, err := os.ReadFile(packed)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// zipped is an uploaded file as GitHub serves it.
func zipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	file, err := archive.CreateHeader(&zip.FileHeader{Name: "go-build-cache.tar.zst", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type restoredArtifact struct {
	restored bool      // the step told the later ones that the cache is in place
	content  string    // of the cache's one file
	used     time.Time // that file's modification time
	calls    []string
	out      string
}

// restoreArtifact runs the shipped restore step against the runs GitHub lists,
// newest first, over a build directory that already holds an entry. It fails
// the test when the step fails or leaves anything beside the build directory.
func restoreArtifact(t *testing.T, runs []artifactRun, vars ...string) restoredArtifact {
	t.Helper()
	stub, parent := t.TempDir(), t.TempDir()
	write := func(name string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stub, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	list := func(name, key string, value any) {
		t.Helper()
		data, err := json.Marshal(map[string]any{key: value})
		if err != nil {
			t.Fatal(err)
		}
		write(name, data, 0o644)
	}
	write("gh", []byte(ghArtifactStub), 0o755)
	if runs != nil {
		list("runs.json", "workflow_runs", runs)
	}
	for _, run := range runs {
		list(fmt.Sprintf("artifacts-%d.json", run.ID), "artifacts", append([]runArtifact{}, run.artifacts...))
		for _, artifact := range run.artifacts {
			write(fmt.Sprintf("%d.zip", artifact.ID), artifact.zip, 0o644)
		}
	}
	build := filepath.Join(parent, "go-build")
	entry := filepath.Join(build, "ab", "entry-d")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(stub, "output")
	cmd := exec.Command("bash", "-e", "-c", actionStep(t, ".github/actions/go-cache-restore/action.yml", "Restore the Go build cache main last uploaded").Run)
	cmd.Env = append(os.Environ(),
		"PATH="+stub+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_REPOSITORY="+artifactRepository,
		"GITHUB_OUTPUT="+output,
		"ARTIFACT="+artifactName,
		"BUILD_DIR="+build,
		"SECONDS_ALLOWED=60",
	)
	cmd.Env = append(cmd.Env, vars...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a job without its cache must go on, but the step failed: %v\n%s", err, out)
	}
	got := restoredArtifact{out: string(out)}
	if data, err := os.ReadFile(output); err == nil {
		got.restored = strings.Contains(string(data), "restored=true")
	}
	if data, err := os.ReadFile(filepath.Join(stub, "calls")); err == nil {
		got.calls = strings.Fields(string(data))
	}
	data, err := os.ReadFile(entry)
	if err != nil {
		t.Fatalf("the build directory lost its entry: %v\n%s", err, out)
	}
	got.content = string(data)
	info, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	got.used = info.ModTime()
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 {
		t.Errorf("the step left %v beside the build directory\n%s", left, out)
	}
	return got
}

func requireArtifactTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "timeout", "unzip", "zstd"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed: %v", tool, err)
		}
	}
}

// What the save action packs is what a later job gets back, in place of
// whatever the directory held, with the modification times go-cache-save
// reads to tell used entries from unused ones. It comes from the newest push
// to main that has it: a run still in progress has none, and an expired one
// cannot be downloaded.
func TestGoCacheArtifactRestoresWhatMainLastUploaded(t *testing.T) {
	requireArtifactTools(t)
	used := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	newest, older := zipped(t, packedCache(t, "newest", used)), zipped(t, packedCache(t, "older", used))
	got := restoreArtifact(t, []artifactRun{
		mainPush(9),
		mainPush(8, runArtifact{ID: 80, Name: artifactName, Expired: true, zip: older}),
		mainPush(7, runArtifact{ID: 70, Name: "another-name", zip: older}, runArtifact{ID: 71, Name: artifactName, zip: newest}),
		mainPush(6, runArtifact{ID: 60, Name: artifactName, zip: older}),
	})
	if !got.restored || got.content != "newest" || !got.used.Equal(used) {
		t.Fatalf("restored %v, content %q last used %v; want the newest unexpired artifact\n%s", got.restored, got.content, got.used, got.out)
	}
}

// Anyone's pull request can upload an artifact under any name. Only a run of
// ci.yml that a push to this repository's main started may supply one.
func TestGoCacheArtifactComesOnlyFromPushesToMain(t *testing.T) {
	requireArtifactTools(t)
	planted := zipped(t, packedCache(t, "planted", time.Now()))
	for name, change := range map[string]func(*artifactRun){
		"pull request from a fork's main": func(run *artifactRun) {
			run.Event = "pull_request"
			run.HeadRepository.FullName = "fork/repo"
		},
		"push in another repository": func(run *artifactRun) { run.HeadRepository.FullName = "fork/repo" },
		"pull request":               func(run *artifactRun) { run.Event = "pull_request" },
		"dispatch on main":           func(run *artifactRun) { run.Event = "workflow_dispatch" },
		"push to another branch":     func(run *artifactRun) { run.HeadBranch = "topic" },
		"another workflow":           func(run *artifactRun) { run.Path = ".github/workflows/other.yml" },
	} {
		t.Run(name, func(t *testing.T) {
			run := mainPush(9, runArtifact{ID: 90, Name: artifactName, zip: planted})
			change(&run)
			got := restoreArtifact(t, []artifactRun{run})
			if got.restored || got.content != "before" {
				t.Fatalf("took an artifact from this run\n%s", got.out)
			}
			if len(got.calls) != 1 {
				t.Errorf("asked about a run it may not use: %v", got.calls)
			}
		})
	}
}

// Without a whole artifact in the time allowed the job goes on with what it
// had: the step succeeds, says nothing was restored and changes nothing.
func TestGoCacheArtifactFailuresLeaveTheJobAsItWas(t *testing.T) {
	requireArtifactTools(t)
	packed := packedCache(t, "artifact", time.Now())
	whole := zipped(t, packed)
	damaged := bytes.Clone(whole)
	damaged[len(damaged)/2] ^= 0xff
	// 16 bytes into the archive's directory entry is the file's checksum.
	mismatched := bytes.Clone(whole)
	mismatched[bytes.LastIndex(mismatched, []byte("PK\x01\x02"))+16] ^= 0xff
	serving := func(data []byte) []artifactRun {
		return []artifactRun{mainPush(9, runArtifact{ID: 90, Name: artifactName, zip: data})}
	}
	for name, test := range map[string]struct {
		runs []artifactRun
		vars []string
	}{
		"the runs cannot be listed":         {},
		"no run has it":                     {runs: []artifactRun{mainPush(9)}},
		"the download breaks off":           {runs: serving(whole[:len(whole)/2])},
		"the download is damaged":           {runs: serving(damaged)},
		"the checksum does not match":       {runs: serving(mismatched)},
		"the upload was cut short":          {runs: serving(zipped(t, packed[:len(packed)/2]))},
		"the download outlasts its seconds": {runs: serving(whole), vars: []string{"GH_STUB_STALL=30", "SECONDS_ALLOWED=1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := restoreArtifact(t, test.runs, test.vars...)
			if got.restored || got.content != "before" {
				t.Fatalf("restored %v, content %q; want nothing restored and the directory as it was\n%s", got.restored, got.content, got.out)
			}
		})
	}
}

// resolveCacheKeys runs go-cache-restore's key resolution for a kind and
// returns what it gives later steps of the action, and later steps of the job.
func resolveCacheKeys(t *testing.T, kind string) (outputs, env string) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("bash", "-c", actionStep(t, ".github/actions/go-cache-restore/action.yml", "Resolve Go cache keys").Run)
	outputPath, envPath := filepath.Join(dir, "output"), filepath.Join(dir, "env")
	cmd.Env = append(os.Environ(),
		"KIND="+kind,
		"ImageOS=ubuntu24",
		"GITHUB_SHA="+strings.Repeat("a", 40),
		"GITHUB_OUTPUT="+outputPath,
		"GITHUB_ENV="+envPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("key resolution for %q: %v\n%s", kind, err, out)
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return read(outputPath), read(envPath)
}

// resolvedValue is NAME's value in NAME=value lines.
func resolvedValue(t *testing.T, lines, name string) string {
	t.Helper()
	for line := range strings.SplitSeq(lines, "\n") {
		if value, ok := strings.CutPrefix(line, name+"="); ok {
			return value
		}
	}
	t.Fatalf("no %s in:\n%s", name, lines)
	return ""
}

// goCacheArtifacts maps every Go cache kind a job restores to the artifact it
// is kept as, or to "" when it is a cache entry.
func goCacheArtifacts(t *testing.T) map[string]string {
	t.Helper()
	artifacts := map[string]string{}
	for _, path := range goCacheWorkflows {
		for _, job := range readCacheWorkflow(t, path) {
			for _, cell := range matrixCells(job) {
				kind := jobKind(job, cell)
				if _, ok := artifacts[kind]; ok || kind == "" {
					continue
				}
				outputs, env := resolveCacheKeys(t, kind)
				artifacts[kind] = resolvedValue(t, outputs, "artifact")
				if got := resolvedValue(t, env, "GO_CACHE_ARTIFACT"); got != artifacts[kind] {
					t.Errorf("kind %s restores artifact %q and saves %q", kind, artifacts[kind], got)
				}
			}
		}
	}
	return artifacts
}

// jobKind is the Go cache kind the job restores in a matrix cell, or "".
func jobKind(job cacheWorkflowJob, cell map[string]string) string {
	kind := ""
	for _, step := range job.Steps {
		if k := restoredKind(step); k != "" && stepRunsInCell(step, cell) {
			kind = expandMatrix(k, cell)
		}
	}
	return kind
}

// A kind is kept in one place: the restore reads the artifact the save
// uploads, and the save then writes no cache entry. Two kinds must not share
// an artifact name, or each would replace the other's cache.
func TestGoCacheKindIsSavedWhereItIsRestored(t *testing.T) {
	const restoreAction, saveAction = ".github/actions/go-cache-restore/action.yml", ".github/actions/go-cache-save/action.yml"
	names := map[string]string{}
	for kind, name := range goCacheArtifacts(t) {
		if other := names[name]; other != "" && name != "" {
			t.Errorf("kinds %s and %s share the artifact %s", kind, other, name)
		}
		names[name] = kind
	}
	if len(names) < 2 {
		t.Fatal("no kind is kept as an artifact")
	}

	restore := actionStep(t, restoreAction, "Restore the Go build cache main last uploaded")
	if got := restore.Env["ARTIFACT"]; got != "${{ steps.keys.outputs.artifact }}" {
		t.Errorf("the restore asks for %q, want the resolved artifact", got)
	}
	pack, upload := actionStep(t, saveAction, "Pack the Go build cache"), actionStep(t, saveAction, "Upload the Go build cache")
	if got := upload.With["name"]; got != "${{ env.GO_CACHE_ARTIFACT }}" {
		t.Errorf("the upload is named %q, want the resolved artifact", got)
	}
	if upload.With["path"] != pack.Env["PACKED"] {
		t.Errorf("the upload takes %q, but the cache is packed at %q", upload.With["path"], pack.Env["PACKED"])
	}
	for _, condition := range []string{"github.event_name == 'push'", "github.ref == 'refs/heads/main'", "env.GO_CACHE_ARTIFACT != ''"} {
		if !strings.Contains(pack.If, condition) {
			t.Errorf("the pack step runs if %q, without %s", pack.If, condition)
		}
	}
	if !strings.Contains(upload.If, "steps.pack.outcome == 'success'") {
		t.Errorf("the upload runs if %q, not only after a complete pack", upload.If)
	}
	if save := actionStep(t, saveAction, "Save Go build cache"); !strings.Contains(save.If, "env.GO_CACHE_ARTIFACT == ''") {
		t.Errorf("a kind kept as an artifact is saved as a cache entry too: if %q", save.If)
	}
}
