package inputaudit

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// straceRequiredEnv makes a missing strace a failure instead of a skip. The
// scheduled audit sets it, since no other runner installs strace.
const straceRequiredEnv = "EVENER_TEST_STRACE_REQUIRED"

func needStrace(t *testing.T) {
	t.Helper()
	if _, err := Tracer(); err != nil {
		if os.Getenv(straceRequiredEnv) != "" && !errors.Is(err, ErrTraced) {
			t.Fatal(err)
		}
		t.Skip(err)
	}
}

// toyRepo is a checkout shaped like this one for the planner: a root module,
// and a llm module whose lanes a change to the web frontend skips.
func toyRepo(t *testing.T, llmTest string) string {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	for name, content := range map[string]string{
		"go.work":       "go 1.27.0\n\nuse (\n\t.\n\t./llm\n)\n",
		"go.mod":        "module toy.test/repo\n\ngo 1.27.0\n",
		"llm/go.mod":    "module toy.test/repo/llm\n\ngo 1.27.0\n",
		"llm/llm.go":    "package llm\n",
		"llm/a_test.go": llmTest,
		"cmd/evener-hub/frontend/src/undeclared.ts": "export {};\n",
		"cmd/evener-hub/frontend/src/declared.ts":   "export {};\n",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "init", "-q")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "toy")
	return root
}

func newAuditor(t *testing.T, root string) *Auditor {
	t.Helper()
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "")
	a, err := New(t.Context(), root, testfs.CanonicalTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// toyTest names one frontend file outright and computes the other's name, so
// the planner can tie only the first to the package.
const toyTest = `package llm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func read(t *testing.T, name string) {
	if _, err := os.ReadFile(name); err != nil {
		t.Fatal(err)
	}
}

func TestDeclared(t *testing.T) {
	read(t, filepath.Join("..", "cmd", "evener-hub", "frontend", "src", "declared.ts"))
}

func TestQuiet(t *testing.T) {}

func TestComputed(t *testing.T) {
	front := strings.ToLower("FRONT") + "end"
	read(t, filepath.Join("..", "cmd", "evener-hub", front, "src", strings.Join([]string{"un", "declared", ".ts"}, "")))
}

func TestSkipped(t *testing.T) { t.Skip() }
`

const undeclared = "cmd/evener-hub/frontend/src/undeclared.ts"

func files(found []Finding) []string {
	var names []string
	for _, f := range found {
		names = append(names, f.File)
	}
	return names
}

func TestFindingsAreTheTouchedFilesWhoseChangeSkipsALane(t *testing.T) {
	a := newAuditor(t, toyRepo(t, toyTest))
	src := "cmd/evener-hub/frontend/src"
	for _, tc := range []struct {
		name string
		repo map[string]string
		want []string
	}{
		{"a named file", map[string]string{src + "/declared.ts": "r"}, nil},
		{"an unnamed file read", map[string]string{undeclared: "r git"}, []string{undeclared}},
		{"an unnamed file asked about", map[string]string{undeclared: "s git"}, []string{undeclared}},
		{"its own source", map[string]string{"llm/llm.go": "r"}, nil},
		{"a file that runs every lane", map[string]string{"go.mod": "r"}, nil},
		{"a directory listed", map[string]string{src: "l"}, []string{src + "/" + newEntry, src + "/" + newEntry + ".go"}},
		{"a directory asked about", map[string]string{src: "s"}, nil},
		{"a file looked for in vain", map[string]string{src + "/new.ts": "a"}, []string{src + "/new.ts"}},
		{"a file the run made", map[string]string{src + "/made.ts": "w"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found := a.findings(&Observation{Package: "llm", Repo: tc.repo})
			if got := files(found); !slices.Equal(got, tc.want) {
				t.Fatalf("findings = %q, want %q", got, tc.want)
			}
			for _, f := range found {
				if !slices.Contains(f.SkippedLanes, "tests-parts/nonroot") {
					t.Errorf("%s: skipped lanes = %q, want the lane that runs llm's tests", f.File, f.SkippedLanes)
				}
			}
		})
	}
}

func TestPlaceSortsPathsByWhoOwnsThem(t *testing.T) {
	a := newAuditor(t, toyRepo(t, toyTest))
	home := filepath.Join(a.scratch, "run")
	goMod := filepath.Join(a.root, "go.mod")
	seen := &trace{By: map[string]map[string]touchKind{goMod: {"llm.test": didRead | didStat, "go list<make": didStat}}, Paths: map[string]touchKind{
		goMod:                                        didRead | didStat,
		filepath.Join(a.root, ".git", "index"):       didRead,
		filepath.Join(home, "tmp", "x"):              didRead,
		filepath.Join(a.goEnv["GOROOT"], "src", "x"): didRead,
		"/etc/passwd":                                didRead,
	}}
	o := &Observation{}
	a.place(o, seen, home)
	for name, got := range map[string]map[string]string{"go.mod": o.Repo, "index": o.Git, "/etc/passwd": o.Outside} {
		if keys := slices.Collect(maps.Keys(got)); !slices.Equal(keys, []string{name}) {
			t.Errorf("paths = %q, want only %s", keys, name)
		}
	}
	if got, want := o.Repo["go.mod"], "rs go list<make:s, llm.test"; got != want {
		t.Errorf("go.mod touched %q, want %q", got, want)
	}
}

// The whole audit against a real test binary: a file read through a computed
// path is found, and pinned on the test that reads it.
func TestAuditNamesTheTestThatReadsAnUndeclaredFile(t *testing.T) {
	needStrace(t)
	a := newAuditor(t, toyRepo(t, toyTest))
	var observations []*Observation
	var findings []Finding
	err := a.Audit(t.Context(), "llm", GateTests(), false, func(o *Observation, found []Finding) {
		if o != nil {
			observations = append(observations, o)
		}
		findings = append(findings, found...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 {
		t.Fatalf("%d observations, want one process", len(observations))
	}
	if o := observations[0]; o.Ran != 3 || !slices.Equal(o.Skipped, []string{"TestSkipped"}) {
		t.Fatalf("ran %d, skipped %q", o.Ran, o.Skipped)
	}
	if len(findings) != 1 || findings[0].File != undeclared || findings[0].Test != "TestComputed" {
		t.Fatalf("findings = %+v, want %s read by TestComputed", findings, undeclared)
	}
}

// Every lane's own command is audited too: what it reads that a change would
// not run it for is a finding, and the same file is fine for a lane that a
// change to it runs.
func TestAuditLaneHoldsACommandAgainstItsOwnLane(t *testing.T) {
	needStrace(t)
	a := newAuditor(t, toyRepo(t, toyTest))
	for lane, want := range map[string][]string{"tests-parts/nonroot": {undeclared}, "web-unit": nil} {
		o, found, err := a.AuditLane(t.Context(), lane, []string{"cat", undeclared}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if got := files(found); !slices.Equal(got, want) {
			t.Errorf("%s: findings = %q, want %q (saw %v)", lane, got, want, o.Repo)
		}
	}
	if _, _, err := a.AuditLane(t.Context(), "web-unit", []string{"false"}, io.Discard); err == nil {
		t.Error("a command that failed counts as observed")
	}
	if _, _, err := a.AuditLane(t.Context(), "no-such-lane", []string{"true"}, io.Discard); err == nil {
		t.Error("a lane the planner does not know was audited")
	}
}

// A test can leave a daemon running, which its own end does not wait for.
func TestAuditDoesNotWaitForWhatACommandLeavesRunning(t *testing.T) {
	needStrace(t)
	a := newAuditor(t, toyRepo(t, toyTest))
	o, found, err := a.AuditLane(t.Context(), "tests-parts/nonroot", []string{"sh", "-c", "sleep 86400 & exec cat " + undeclared}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.Left, []string{"sleep"}) {
		t.Errorf("left running = %q, want the sleep", o.Left)
	}
	if got := files(found); !slices.Equal(got, []string{undeclared}) {
		t.Errorf("findings = %q, want %s", got, undeclared)
	}
	o, _, err = a.AuditLane(t.Context(), "tests-parts/nonroot", []string{"sh", "-c", "sleep 86400 & kill -KILL $!; wait"}, io.Discard)
	if err != nil || len(o.Left) != 0 {
		t.Errorf("a killed process counts as left running: %q, %v", o.Left, err)
	}
	if _, _, err := a.AuditLane(t.Context(), "tests-parts/nonroot", []string{"sh", "-c", "kill -KILL $$"}, io.Discard); err == nil {
		t.Error("a command that was killed counts as observed")
	}
}

func TestPartsCoverEveryTestOnce(t *testing.T) {
	a := newAuditor(t, toyRepo(t, toyTest))
	b, err := a.build(t.Context(), "llm")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for part := 1; part <= 3; part++ {
		selected := GateTests()
		selected.Part, selected.Parts = part, 3
		tests, err := b.tests(t.Context(), selected)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, tests...)
	}
	slices.Sort(got)
	if want := []string{"TestComputed", "TestDeclared", "TestQuiet", "TestSkipped"}; !slices.Equal(got, want) {
		t.Fatalf("tests = %q, want %q", got, want)
	}
}

// A file added to an embedded directory changes the binary, and so does a Go
// file there, although it is source of no package the binary imports.
func TestCompiledInputsIncludeFilesAnEmbedWouldTake(t *testing.T) {
	root := toyRepo(t, "package llm\n\nimport (\n\t\"embed\"\n\t\"testing\"\n)\n\n//go:embed all:tree one/*.md\nvar files embed.FS\n\nfunc TestEmbed(t *testing.T) { _ = files }\n")
	for _, name := range []string{"llm/tree/sub/a.txt", "llm/one/b.md"} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := newAuditor(t, root)
	got, err := a.compiled(t.Context(), "llm")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"llm/a_test.go", "llm/llm.go",
		"llm/one/b.md", "llm/one/" + newEntry + ".md",
		"llm/tree/sub/a.txt", "llm/tree/sub/" + newEntry, "llm/tree/sub/" + newEntry + ".go", "llm/tree/sub/" + newEntry + ".txt",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("compiled = %q\nwant       %q", got, want)
	}
}
