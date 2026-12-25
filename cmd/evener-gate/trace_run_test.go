package gate

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// Each test runner says in its own way what skipped, and only what skipped.
func TestSkipsAreReadFromEveryRunner(t *testing.T) {
	dir := t.TempDir()
	ran := stepRun{output: filepath.Join(dir, "output"), rows: filepath.Join(dir, "rows"), report: filepath.Join(dir, "report")}
	for file, content := range map[string]string{
		ran.output: strings.Join([]string{
			"=== RUN   TestA", "--- SKIP: TestA (0.00s)", "    a_test.go:3: reason", "--- PASS: TestB (0.00s)", "    --- SKIP: TestB/sub (0.00s)",
			"PASS", "ok  \texample.com/one\t0.1s",
			"--- SKIP: TestC (0.00s)", "FAIL\texample.com/two\t0.1s",
			"ok  \texample.com/three\t0.1s",
			"\x1b[2m      Tests \x1b[22m \x1b[1m\x1b[32m10 passed\x1b[39m\x1b[22m\x1b[2m | \x1b[22m\x1b[33m4 skipped\x1b[39m\x1b[90m (14)\x1b[39m",
			"  2 skipped", "# skipped 1", "ℹ skipped 0", "  8 passed (3.1s)",
		}, "\n"),
		ran.rows:   "TEST\texample.com/four\tTestD\t0.000\nSKIP\texample.com/four\tTestD\nTEST\texample.com/four\tTestE\t0.100\n",
		ran.report: `{"numPendingTests": 8, "numPassedTests": 100}`,
	} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	found, err := readSkips(ran)
	if err != nil {
		t.Fatal(err)
	}
	maps.DeleteFunc(found.tests, func(_ string, tests []string) bool { return len(tests) == 0 })
	want := map[string][]string{"example.com/one": {"TestA", "TestB/sub"}, "example.com/two": {"TestC"}, "example.com/four": {"TestD"}}
	if !maps.EqualFunc(found.tests, want, slices.Equal) || found.others != 4+2+1+8 {
		t.Errorf("skipped %v and %d others", found.tests, found.others)
	}
}

// The trace of a lane goes red for a test that reads a file no rule counts, for
// one that stays away from the tracer, and for a step that fails, and for
// nothing else.
func TestTheTraceOfALane(t *testing.T) {
	if os.Getenv("EVENER_STRACE_TESTS") == "" {
		t.Skip("needs strace; EVENER_STRACE_TESTS=1 runs it")
	}
	const (
		laneID = "tests-parts/nonroot-rest"
		unseen = "docs/developing-evener/testing.md"
	)
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"reads what counts":    {`read(t, "mobile-native/app.json")`, ""},
		"reads what does not":  {`read(t, "DOCS/DEVELOPING-EVENER/TESTING.MD")`, unseen},
		"skips here and there": {"t.Skip()", ""},
		"skips only here": {`status, _ := os.ReadFile("/proc/self/status")
	if !strings.Contains(string(status), "\nTracerPid:\t0\n") {
		t.Skip()
	}`, "fixture.test/repo/llm.TestPlanted"},
		"fails": {"t.Fail()", "TestPlanted"},
	} {
		t.Run(name, func(t *testing.T) {
			files := fixtureFiles()
			files["llm/planted_test.go"] = `package llm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func read(t *testing.T, name string) {
	if _, err := os.ReadFile(filepath.Join("..", strings.ToLower(name))); err != nil {
		t.Fatal(err)
	}
}

func TestPlanted(t *testing.T) {
	` + tc.body + "\n}\n"
			const timeout = "    timeout-minutes: 30\n"
			head, rest, _ := strings.Cut(files[workflowFile], "  tests-parts:\n")
			files[workflowFile] = head + "  tests-parts:\n" + strings.Replace(rest, timeout, timeout+`    steps:
      - name: Test
        working-directory: llm
        run: go test -count=1 -v ./...
`, 1)
			root := writeFixture(t, files)
			gittest.Run(t, root, "init", "-q", "-b", "main")
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-q", "-m", "base")
			var report strings.Builder
			err := traceCommand(root, laneID, &report)
			said := report.String()
			if err != nil {
				said += err.Error()
			}
			if (err != nil) != (tc.want != "") || !strings.Contains(said, tc.want) {
				t.Errorf("the trace ended with %v\n%s", err, said)
			}
			if tc.want == unseen && (!strings.Contains(said, laneID) || !strings.Contains(said, "llm.test")) {
				t.Errorf("it does not say which lane and program: %v", err)
			}
		})
	}
}
