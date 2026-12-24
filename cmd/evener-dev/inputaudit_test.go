package dev

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/devtool/inputaudit"
	"primeradiant.com/evener/internal/testfs"
)

func TestInputAuditNeedsAPackage(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := runInputAudit(nil, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// The exit code is what a scheduled run reads: 1 names an undeclared input
// and the test that read it, 2 says a package was not seen in full.
func TestInputAuditExitTellsAnUndeclaredInputFromAnUnobservedPackage(t *testing.T) {
	if _, err := inputaudit.Tracer(); err != nil {
		if os.Getenv("EVENER_TEST_STRACE_REQUIRED") != "" && !errors.Is(err, inputaudit.ErrTraced) {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "")
	const read = "cmd/evener-hub/frontend/src/read.ts"
	for _, tc := range []struct {
		name, body string
		code       int
		names      []string
	}{
		{"nothing undeclared", ``, 0, nil},
		{"a file under a computed path", `
	front := strings.ToLower("FRONT") + "end"
	if _, err := os.ReadFile("../cmd/evener-hub/" + front + "/src/" + "read" + ".ts"); err != nil {
		t.Fatal(err)
	}`, 1, []string{read, "TestToy"}},
		{"a test that fails", `
	t.Fatal(strings.ToLower("NO"), os.Args)`, 2, []string{"TestToy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testfs.CanonicalTempDir(t)
			for name, content := range map[string]string{
				"go.work":    "go 1.27.0\n\nuse (\n\t.\n\t./llm\n)\n",
				"go.mod":     "module toy.test/repo\n\ngo 1.27.0\n",
				"llm/go.mod": "module toy.test/repo/llm\n\ngo 1.27.0\n",
				"llm/a_test.go": "package llm\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n)\n\n" +
					"var _, _ = os.Args, strings.ToLower\n\nfunc TestToy(t *testing.T) {" + tc.body + "\n}\n",
				read: "export {};\n",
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
			recorded := filepath.Join(testfs.CanonicalTempDir(t), "observations")
			// A recorded run is judged as the run itself was.
			for _, args := range [][]string{{"-json", recorded, "-each-test", "./llm"}, {"-from", recorded}} {
				var stdout, stderr strings.Builder
				if code := runInputAudit(append([]string{"-repo", root}, args...), &stdout, &stderr); code != tc.code {
					t.Fatalf("%q: exit = %d, want %d\n%s%s", args, code, tc.code, stdout.String(), stderr.String())
				}
				for _, name := range tc.names {
					if !strings.Contains(stdout.String(), name) {
						t.Errorf("%q: %s is not named in\n%s", args, name, stdout.String())
					}
				}
			}
		})
	}
}
