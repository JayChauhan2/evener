package gate

import (
	"encoding/json"
	"fmt"
	"io"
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

// mainsProgram has main's run of HEAD leave an index, and what it read.
func (s *githubStub) mainsProgram() *session {
	s.t.Helper()
	jobs := s.session(s.prove("HEAD", 1))
	jobs.judge()
	jobs.record()
	var problem strings.Builder
	if code := Run([]string{"facts", "--repo", jobs.checkout, "--facts", filepath.Join(jobs.files, "facts")}, io.Discard, &problem); code != 0 {
		s.t.Fatal(problem.String())
	}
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

// harmlessToTheGate are files that give a tree another gate than main's, or another toolchain
// for it, and ask for nothing new.
var harmlessToTheGate = map[string]string{
	"go.mod": "module fixture.test/repo\n\ngo 1.27.1\n", "go.sum": "// changed\n", "go.work.sum": "// changed\n",
	"cmd/evener-gate/lanes.go": "package changed\n", "cmd/evener-cilanes/lanes.go": "package changed\n",
	"scripts/gate/run.sh": "true # changed\n", ".github/workflows/other.yml": "on: {push: {branches: ['${{ github.ref }}']}}\n",
}

// A program that main built does not know the rules of a tree with another
// gate. What passed on that very tree, whoever ran it, passed by that tree's
// own rules, and nothing else counts.
func TestATreeWithAnotherGateReusesOnlyItsOwnResults(t *testing.T) {
	s := newGithubStub(t)
	main := s.mainsProgram()
	base := s.resolve("HEAD")
	judge := func(run *observed) verdict {
		jobs := s.session(run)
		jobs.builtFrom = main
		return jobs.judge()
	}
	for file, content := range harmlessToTheGate {
		s.commit(map[string]*string{file: &content})
		first := s.prove("HEAD", 1, startedBy("merge_group"))
		if v := judge(first); v.Refused != "" || !v.OwnGate || v.decided(reused) != nil {
			t.Errorf("%s: refused %q, reused %q of a tree nobody had tested", file, v.Refused, v.decided(reused))
		}
		gittest.Run(t, s.repo, "commit", "-q", "--allow-empty", "-m", "the same files")
		s.prove("HEAD", 1, startedBy("workflow_dispatch"), failedJob("native"))
		if v := judge(s.prove("HEAD", 1, startedBy("merge_group"))); !slices.Equal(v.decided(reused), reusable("native")) || !slices.Equal(v.decided(disputed), []string{"native"}) {
			t.Errorf("%s: refused %q, reused %q, disputed %q", file, v.Refused, v.decided(reused), v.decided(disputed))
		}
		s.commit(map[string]*string{"docs/nobody-reads.md": new("new\n")})
		if v := judge(s.prove("HEAD", 1, startedBy("merge_group"))); v.Refused != "" || v.decided(reused) != nil {
			t.Errorf("%s: refused %q, reused %q of another tree", file, v.Refused, v.decided(reused))
		}
		s.runs = slices.DeleteFunc(s.runs, func(o *observed) bool { return o.Run.ID >= first.Run.ID })
		gittest.Run(t, s.repo, "reset", "-q", "--hard", base)
	}
}

// Two runs of one tree differ in their event, their commit and its history. A
// script or a workflow that newly looks at those may do less in one run than in
// the other, and the program that main built cannot tell.
func TestAScriptThatAsksForMoreIsNotTrusted(t *testing.T) {
	const (
		script, action = "scripts/gate/run.sh", ".github/actions/setup/action.yml"
		onMain         = "if: github.event_name == 'push', "
	)
	native := func(steps string) *string {
		return new(strings.Replace(fixtureWorkflow(), "  native:\n", "  native:\n    steps:\n"+steps, 1))
	}
	composite := func(steps string) *string {
		return new("inputs: {quick: {}}\nruns:\n  using: composite\n  steps:\n" + steps)
	}
	s := newGithubStub(t)
	s.commit(map[string]*string{
		script: new("git diff\n"), "make/testing.mk": new("test:\n"),
		workflowFile: native("    - {run: one}\n    - {" + onMain + "run: two}\n"),
		action:       composite("    - {run: one}\n    - {" + onMain + "run: two}\n"),
	})
	main := s.mainsProgram()
	base := s.resolve("HEAD")
	for name, tc := range map[string]struct {
		edits   map[string]*string
		refused string
	}{
		"what it asked before":              {map[string]*string{script: new("true\n  git diff\n")}, ""},
		"nothing any more":                  {map[string]*string{script: new("true\n")}, ""},
		"something else of git":             {map[string]*string{script: new("git log -1\n")}, machineryDiffers},
		"the same of git twice":             {map[string]*string{script: new("git diff\ngit diff\n")}, machineryDiffers},
		"the event":                         {map[string]*string{script: new("git diff\n[ \"$GITHUB_EVENT_NAME\" = push ]\n")}, machineryDiffers},
		"GitHub, in a new script":           {map[string]*string{"scripts/gate/new.sh": new("gh api user\n")}, machineryDiffers},
		"the commit's files":                {map[string]*string{"make/testing.mk": new("test:\n\tcat .git/HEAD\n")}, machineryDiffers},
		"nothing more, in a job":            {map[string]*string{workflowFile: native("    - {run: changed}\n    - {" + onMain + "run: two}\n    - {run: three}\n")}, ""},
		"the event before another step":     {map[string]*string{workflowFile: native("    - {" + onMain + "run: one}\n    - {run: two}\n")}, machineryDiffers},
		"the event for a whole job":         {map[string]*string{workflowFile: native("    - {run: one}\n    if: github.event_name == 'push'\n")}, machineryDiffers},
		"what an earlier step found":        {map[string]*string{workflowFile: native("    - {run: '${{ steps.one.outputs.quick }}'}\n")}, machineryDiffers},
		"nothing more, in an action":        {map[string]*string{action: composite("    - {run: changed}\n    - {" + onMain + "run: two}\n")}, ""},
		"the event elsewhere, in an action": {map[string]*string{action: composite("    - {" + onMain + "run: one}\n    - {run: two}\n")}, machineryDiffers},
		"an input, in an action":            {map[string]*string{action: composite("    - {run: '${{ inputs.quick }}'}\n")}, machineryDiffers},
	} {
		s.commit(tc.edits)
		s.prove("HEAD", 1, startedBy("workflow_dispatch"))
		jobs := s.session(s.prove("HEAD", 1, startedBy("merge_group")))
		jobs.builtFrom = main
		if v := jobs.judge(); v.Refused != tc.refused || (v.decided(reused) == nil) != (tc.refused != "") {
			t.Errorf("a script asks for %s: refused %q, reused %q", name, v.Refused, v.decided(reused))
		}
		s.runs = s.runs[:1]
		gittest.Run(t, s.repo, "reset", "-q", "--hard", base)
	}
}

// The index keeps what failed longer than a pass lasts. When main was quiet for
// longer than that, what failed in between is in no index, and is asked for.
func TestAFailureWhileMainWasQuietIsNotForgotten(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	main := s.mainsProgram()
	quiet := s.now.Add(-passLifetime - 48*time.Hour)
	x, err := readIndex(s.indexes[main.run.Run.ID])
	if err != nil {
		t.Fatal(err)
	}
	x.To = quiet
	if s.indexes[main.run.Run.ID], err = json.Marshal(x); err != nil {
		t.Fatal(err)
	}
	s.prove("HEAD", 1, startedBy("merge_group"), failedJob(lane), func(o *observed) {
		o.Run.CreatedAt = quiet.Add(24 * time.Hour)
	})
	jobs := s.session(s.prove("HEAD", 1, startedBy("merge_group")))
	jobs.builtFrom = main
	if v := jobs.judge(); v.Refused != "" || !slices.Equal(v.decided(disputed), []string{lane}) {
		t.Errorf("refused %q, disputed %q", v.Refused, v.decided(disputed))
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
		"the runs are not listed":     {func() { s.overrides[programsOnMain] = nil }, nil},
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
