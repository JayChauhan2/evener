package gate

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// mainsProgram has main's run of HEAD leave an index, and what it read.
func (s *githubStub) mainsProgram() *session {
	s.t.Helper()
	jobs := s.session(s.prove("HEAD", 1))
	jobs.judge()
	jobs.record()
	return &jobs
}

// The program main's run built knows the tree only by what it fetches and what
// that run had read. It must say what the tree's own program says of it.
func TestMainsProgramJudgesAsTheTreesOwnDoes(t *testing.T) {
	s := newGithubStub(t)
	main := s.mainsProgram()
	const agentTest = "agent/session/session_test.go"
	for name, edits := range map[string]map[string]*string{
		"nothing changed":            {},
		"a TypeScript file":          {"mobile-native/src/app.tsx": new("export const a = 1;\n")},
		"a new Go file":              {"internal/other/other.go": new("package other\n")},
		"a Go test names a document": {agentTest: new("package session\n\nimport \"os\"\n\nvar _, _ = os.ReadFile(\"../../docs/guide.md\")\n"), "docs/guide.md": new("new\n")},
		"TypeScript names a Go file": {"mobile-native/src/pin.test.ts": new("import { readFileSync } from 'node:fs';\nreadFileSync('../../agent/session/session.go');\n")},
		"a Go file moves":            {"internal/prebuilt/prebuilt.go": nil, "internal/prebuilt/moved.go": new("package prebuilt\n\nconst Target = \"./cmd/evener\"\n")},
		"a module of another's":      {"docs/example/go.mod": new("module example.test\n"), "docs/example/main.go": new("package main\n")},
	} {
		if len(edits) > 0 {
			s.commit(edits)
		}
		run := s.prove("HEAD", 1, startedBy("merge_group"))
		own, prebuilt := s.session(run), s.session(run)
		prebuilt.builtFrom = main
		want, got := own.judge(), prebuilt.judge()
		if got.Refused != "" || got.Commit != run.Commit || len(got.Checks) != len(catalog) || got.Attempt != want.Attempt {
			t.Errorf("after %s: refused %q, judged %d checks of %s", name, got.Refused, len(got.Checks), got.Commit)
			continue
		}
		for i, check := range want.Checks {
			if other := got.Checks[i]; other.Check != check.Check || other.Decision != check.Decision || other.Reason != check.Reason || (other.Cites == nil) != (check.Cites == nil) || check.Cites != nil && other.Cites.Job != check.Cites.Job {
				t.Errorf("after %s: %+v, and the tree's own program says %+v", name, other, check)
			}
		}
	}
}

// A tree that differs from main's in what the program is built from may have
// rules that the program does not know.
func TestMainsProgramRefusesATreeWithAnotherGate(t *testing.T) {
	s := newGithubStub(t)
	main := s.mainsProgram()
	base := s.resolve("HEAD")
	for _, file := range []string{"go.mod", "go.sum", "go.work.sum", "cmd/evener-gate/lanes.go", "cmd/evener-cilanes/lanes.go", "scripts/gate/run.sh", ".github/workflows/other.yml"} {
		content := "// changed\n"
		if strings.HasSuffix(file, ".go") {
			content = "package changed\n"
		}
		s.commit(map[string]*string{file: &content})
		jobs := s.session(s.prove("HEAD", 1, startedBy("merge_group")))
		jobs.builtFrom = main
		if v := jobs.judge(); v.Refused != machineryDiffers || v.Checks != nil {
			t.Errorf("%s: refused %q", file, v.Refused)
		}
		gittest.Run(t, s.repo, "reset", "-q", "--hard", base)
	}
}

// runPrebuiltStep runs the judge job's first step and returns what it handed
// on. Each run's program says only which commit it was told it was built from.
func (s *githubStub) runPrebuiltStep(script string) (output string, err error) {
	s.t.Helper()
	s.answers()
	dir := s.t.TempDir()
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
	cmd.Env = append(os.Environ(), "RUNNER_TEMP="+dir, "VERDICT="+filepath.Join(dir, "verdict.json"),
		"GITHUB_OUTPUT="+filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"))
	err = cmd.Run()
	written, _ := os.ReadFile(filepath.Join(dir, "output"))
	return string(written), err
}

// The program decides what is skipped, so the judge job takes it only from a
// run that may leave the index, and otherwise from nowhere.
func TestTheJudgeJobTakesOnlyMainsProgram(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	workflow, _ := readRealWorkflow(t)
	steps := workflow[judgeJob].Steps
	i := slices.IndexFunc(steps, func(step workflowStep) bool { return step.ID == "prebuilt" })
	if i != 0 {
		t.Fatalf("the judge job's step prebuilt is number %d", i)
	}
	script := steps[i].Run
	s := newGithubStub(t)
	leave := func(o *observed) map[string]any {
		return map[string]any{
			fmt.Sprintf("actions/runs/%d/artifacts?name=gate-program", o.Run.ID): map[string]any{"artifacts": []map[string]any{{"id": o.Run.ID, "expired": false}}},
			fmt.Sprintf("actions/artifacts/%d/zip", o.Run.ID):                    archive(t, map[string]string{"facts.json": "{}", "evener-gate": "#!/bin/sh\necho \"$*\" > \"$VERDICT\"\n"}),
		}
	}
	older := s.prove("HEAD", 1)
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	newer := s.prove("HEAD", 1)
	both := leave(older)
	maps.Copy(both, leave(newer))
	list := fmt.Sprintf("actions/runs/%d/artifacts?name=gate-program", newer.Run.ID)
	type spoiled struct {
		spoil func()
		want  *observed
	}
	cases := map[string]spoiled{
		"both left one":       {func() {}, newer},
		"the newer left none": {func() { s.overrides[list] = map[string]any{"artifacts": []any{}} }, older},
		"the newer's expired": {func() {
			s.overrides[list] = map[string]any{"artifacts": []map[string]any{{"id": newer.Run.ID, "expired": true}}}
		}, older},
		"main never held the newer":   {func() { s.overrides[comparedToMain(newer)] = map[string]string{"status": "diverged"} }, older},
		"main lost the newer":         {func() { s.overrides[comparedToMain(newer)] = map[string]string{"status": "behind"} }, older},
		"nobody says what main holds": {func() { s.overrides[comparedToMain(newer)] = nil }, nil},
		"main is something new":       {func() { s.overrides[comparedToMain(newer)] = map[string]string{"status": "new"} }, nil},
		"the runs are not listed":     {func() { s.overrides[latestOnMain] = nil }, nil},
		"it is not handed over":       {func() { s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", newer.Run.ID)] = nil }, nil},
		"the program fails": {func() {
			s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", newer.Run.ID)] = archive(t, map[string]string{"evener-gate": "#!/bin/sh\nexit 1\n"})
		}, nil},
	}
	for name, change := range strangers {
		cases["the newer is a run "+name] = spoiled{func() { change(newer) }, older}
	}
	for name, tc := range cases {
		before := newer.Run
		s.overrides = maps.Clone(both)
		tc.spoil()
		output, err := s.runPrebuiltStep(script)
		if took := tc.want != nil && strings.HasPrefix(output, "verdict=") && strings.Contains(output, " --built-from "+tc.want.Run.HeadSHA+" "); took != (err == nil) || took != (tc.want != nil) || (output == "") != (tc.want == nil) {
			t.Errorf("when %s: handed on %q, %v", name, output, err)
		}
		newer.Run = before
	}
}

// Without what main's run read the program gives no verdict at all, and the
// job goes on to the tree's own.
func TestMainsProgramGivesNoVerdictWithoutWhatItRead(t *testing.T) {
	s := newGithubStub(t)
	main := s.mainsProgram()
	jobs := s.session(s.prove("HEAD", 1))
	jobs.builtFrom = main
	facts := filepath.Join(main.files, "facts")
	good, err := os.ReadFile(facts)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"empty": "", "cut short": string(good[:len(good)/2]), "of nothing": "{}", "of Go alone": `{"go":{"a":{}},"typescript":{}}`,
		"of another version": strings.Replace(string(good), "{", `{"new":1,`, 1),
	} {
		if err := os.WriteFile(facts, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := jobs.try("judge"); code == 0 {
			t.Errorf("what it read is %s: exit 0", name)
		}
		if _, err := os.Stat(filepath.Join(jobs.files, "verdict")); err == nil {
			t.Errorf("what it read is %s: a verdict", name)
		}
	}
}

// What a run on main read of a file is not read again, whatever the file is
// called now, and Go and TypeScript of the same content are read each its way.
func TestAContentThatIsKnownIsNotReadAgain(t *testing.T) {
	before := memoryTree(fixtureFiles())
	if _, err := loadWorkspace(before); err != nil {
		t.Fatal(err)
	}
	const changed = "package other\n"
	after := memoryTree(fixtureWith(map[string]*string{"internal/other/other.go": new(changed), "mobile-native/src/other.ts": new(changed)}))
	after.known = before.known
	contents, read := after.readBlobs, map[string]int{}
	after.readBlobs = func(ids []string, each func(string, []byte) error) error {
		for _, id := range ids {
			read[id]++
		}
		return contents(ids, each)
	}
	if _, err := loadWorkspace(after); err != nil {
		t.Fatal(err)
	}
	var sources []string
	for name, file := range after.files {
		if n := read[file.blob]; n > 0 && !strings.HasSuffix(name, ".mod") && !strings.HasSuffix(name, ".work") {
			sources = append(sources, fmt.Sprintf("%s %d", name, n))
		}
	}
	slices.Sort(sources)
	if want := []string{"internal/other/other.go 2", "mobile-native/src/other.ts 2"}; !slices.Equal(sources, want) {
		t.Errorf("read %q, want %q", sources, want)
	}
}
