package gate

import (
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/devtool/filetrace"
)

const (
	read   = filetrace.Read
	listed = filetrace.Listed
	asked  = filetrace.Asked
	absent = filetrace.Absent
)

func TestLanesNamedReadsAJobsCells(t *testing.T) {
	for text, want := range map[string][]string{
		"web-unit":                              {"web-unit"},
		"native  api-package":                   {"native", "api-package"},
		"fuzz-parts/{agent,others} fuzz-checks": {"fuzz-parts/agent", "fuzz-parts/others", "fuzz-checks"},
		"":                                      nil,
		"web":                                   nil,
		"fuzz-parts":                            nil,
		"fuzz-parts/{agent}} web-unit":          nil,
		"fuzz-parts/{agent,oth...":              nil,
		"web-unit fuzz-parts/{agent,none,others}": nil,
	} {
		lanes, err := lanesNamed(text)
		var got []string
		for _, l := range lanes {
			got = append(got, l.id())
		}
		if !slices.Equal(got, want) || (err == nil) != (want != nil) {
			t.Errorf("%q names %q, %v", text, got, err)
		}
	}
}

// traced is a tracer on the fixture with the extra files, for a lane whose
// tests ran in the packages given.
func traced(t *testing.T, extra map[string]string, tested ...string) *tracer {
	t.Helper()
	files := fixtureFiles()
	maps.Copy(files, extra)
	a, err := analyzeTree(memoryTree(files))
	if err != nil {
		t.Fatal(err)
	}
	tr := &tracer{analysis: a, root: "/checkout", gitDirs: []string{"/checkout/.git"}, goCache: "/home/me/.cache/go-build", report: io.Discard}
	tr.tested, tr.harmless = map[string]bool{}, map[*harmlessKind]int{}
	for _, dir := range tested {
		tr.tested[dir] = true
	}
	return tr
}

// did is what one program did to one path in one lane.
type did struct {
	lane, program string
	how           filetrace.Touch
	path          string
}

func (tr *tracer) judged(t *testing.T, d did) []touch {
	t.Helper()
	lanes, err := lanesNamed(d.lane)
	if err != nil {
		t.Fatal(err)
	}
	return tr.uncounted(lanes[0], &filetrace.Trace{Touched: map[string]map[string]filetrace.Touch{
		path.Clean("/checkout/" + d.path): {d.program: d.how},
	}})
}

// What no rule counts for a lane is reported with the file and the program, and
// what a rule counts for it, or lies elsewhere, is not.
func TestTheTraceReportsWhatNoRuleCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		did  did
		want []string
	}{
		"read":               {did{"fuzz-parts/others", "cat<bash", read, "docs/developing-evener/testing.md"}, []string{"docs/developing-evener/testing.md"}},
		"asked":              {did{"web-unit", "node<vitest", asked, "llm/llm.go"}, []string{"llm/llm.go"}},
		"counted":            {did{"web-unit", "node<vitest", read, "mobile-native/app.json"}, nil},
		"written":            {did{"web-unit", "sh<make", filetrace.Written, "llm/llm.go"}, nil},
		"looked for":         {did{"fuzz-parts/others", "sh<make", absent, "docs/none.md"}, []string{"docs/none.md"}},
		"listed":             {did{"web-unit", "node<vitest", listed, "llm"}, []string{"llm/" + newFile + ".go"}},
		"listed, not a tree": {did{"web-unit", "node<vitest", listed, "llm/node_modules"}, nil},
		"every file":         {did{"web-unit", "git ls-files<sh", read, ".git/HEAD"}, []string{everyFile}},
		"the index":          {did{"web-unit", "node<vitest", read, ".git/index"}, []string{everyFile}},
		"git's own":          {did{"web-unit", "node<vitest", read, ".git/HEAD"}, nil},
		"elsewhere":          {did{"web-unit", "node<vitest", read, "../checkout-2/llm/llm.go"}, nil},
	} {
		var got []string
		for _, f := range traced(t, nil).judged(t, tc.did) {
			got = append(got, f.file)
			if program, starter, _ := strings.Cut(tc.did.program, "<"); f.lane != tc.did.lane || f.program != program || f.starter != starter {
				t.Errorf("%s: %+v does not say who did it", name, f)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: reported %q, want %q", name, got, tc.want)
		}
	}
}

// Every harmless kind leaves out what it is for, and none of what lies beside
// it: the same file touched in another way, by another program or from another
// lane, and another file touched in the same way.
func TestNoHarmlessKindHidesItsNeighbours(t *testing.T) {
	extra := map[string]string{
		"docs/notes.txt":              "",
		"docs/evidence/measure.go":    "//go:build ignore\n\npackage main\n",
		"docs/evidence/other.go":      "//go:build linux\n\npackage main\n",
		"docs/evidence/add.c":         "",
		"docs/lib/add.c":              "",
		"docs/embedding/embedding.go": "package embedding\n\nimport \"embed\"\n\n//go:embed all:pages\nvar pages embed.FS\n",
		"docs/embedding/pages/a.txt":  "",
		"docs/.gitignore":             "",
		"ios/a.txt":                   "",
		"appwire-client/a.txt":        "",
		"llm/sub/sub.go":              "package sub\n",
	}
	const (
		web, native, build, tagged = "web-unit", "native", "static-build", "lint-tagged"
		checks, golangci           = "fuzz-checks", "lint-golangci"
		hub, race, tests           = "hub-integration", "race-root-parts/hub-1", "tests-parts/root-cli"
		sessionTest                = "agent/session/session_test.go"
		cached                     = "docs/lib/home/me/.cache/go-build/4b/4b02-d"
	)
	covered := map[*harmlessKind]bool{}
	for _, tc := range []struct {
		left did
		// beside are reported, each for the file given or, where a folder is
		// listed, for a file that could be added to it.
		beside map[did]string
	}{
		{did{hub, "go test<sh", read, sessionTest}, map[did]string{
			{hub, "cat<sh", read, sessionTest}:           sessionTest,
			{hub, "compile<go test", read, sessionTest}:  sessionTest,
			{hub, "go list -test<sh", read, sessionTest}: sessionTest,
			{hub, "go vet<sh", read, sessionTest}:        sessionTest,
			{hub, "go test<sh", read, "llm/llm.go"}:      "llm/llm.go",
			{hub, "go test<sh", read, "llm/llm_test.go"}: "llm/llm_test.go",
		}},
		{did{hub, "go vet<sh", asked, sessionTest}, map[did]string{
			{hub, "vet<go vet", asked, sessionTest}: sessionTest,
		}},
		{did{web, "go build<sh", asked, "docs/notes.txt"}, map[did]string{
			{web, "go build<sh", read, "docs/notes.txt"}:          "docs/notes.txt",
			{web, "sh<make", asked, "docs/notes.txt"}:             "docs/notes.txt",
			{web, "go build<sh", asked, "docs/evidence/other.go"}: "docs/evidence/other.go",
			{web, "go build<sh", absent, "docs/notes-2.txt"}:      "docs/notes-2.txt",
		}},
		{did{web, "go list<sh", read, "docs/lib/add.c"}, map[did]string{
			{web, "go list<sh", listed, "docs/lib"}:     "docs/lib/" + newFile + ".go",
			{web, "cc1<gcc", read, "docs/lib/add.c"}:    "docs/lib/add.c",
			{web, "go list<sh", read, "docs/notes.txt"}: "docs/notes.txt",
		}},
		{did{web, "go list<sh", read, "docs/evidence/measure.go"}, map[did]string{
			{web, "compile<go run", read, "docs/evidence/measure.go"}: "docs/evidence/measure.go",
			{web, "go list<sh", read, "docs/evidence/other.go"}:       "docs/evidence/other.go",
		}},
		{did{build, "go build<make", listed, "docs/lib"}, map[did]string{
			{build, "find<make", listed, "docs/lib"}:               "docs/lib/" + newFile,
			{web, "go build<make", listed, "docs/lib"}:             "docs/lib/" + newFile + ".go",
			{web, "go build<make", listed, "docs/embedding/pages"}: "docs/embedding/pages/" + newFile,
		}},
		{did{race, "go list<bash", read, "docs/evidence/other.go"}, map[did]string{
			{race, "go list<hub.test", read, "docs/evidence/other.go"}: "docs/evidence/other.go",
			{race, "go build<bash", read, "docs/evidence/other.go"}:    "docs/evidence/other.go",
			{web, "go list<bash", read, "docs/evidence/other.go"}:      "docs/evidence/other.go",
			{race, "go list<bash", read, "docs/notes.txt"}:             "docs/notes.txt",
		}},
		{did{tests, "go list<bash", listed, "docs/evidence"}, map[did]string{
			{tests, "go list<evener.test", listed, "docs/evidence"}: "docs/evidence/" + newFile + ".go",
		}},
		{did{checks, "bin<go run", listed, "docs/lib"}, map[did]string{
			{checks, "bin<go run", read, "docs/notes.txt"}: "docs/notes.txt",
			{checks, "bin<sh", listed, "docs/lib"}:         "docs/lib/" + newFile,
			{web, "bin<go run", listed, "docs/lib"}:        "docs/lib/" + newFile,
		}},
		{did{tagged, "git grep<bash", listed, "docs/lib"}, map[did]string{
			{golangci, "git grep<bash", listed, "docs/lib"}:   "docs/lib/" + newFile,
			{tagged, "git ls-files<bash", listed, "docs/lib"}: "docs/lib/" + newFile,
			{tagged, "git grep<bash", read, "docs/notes.txt"}: "docs/notes.txt",
		}},
		{did{tagged, "git grep<bash", read, ".git/index"}, map[did]string{
			{tagged, "git grep<golangci-lint", read, ".git/index"}: everyFile,
			{tagged, "git ls-files<bash", read, ".git/index"}:      everyFile,
		}},
		{did{tagged, "git grep<bash", read, "docs/.gitignore"}, map[did]string{
			{tagged, "git ls-files<bash", read, "docs/.gitignore"}: "docs/.gitignore",
		}},
		{did{web, "node<sh", absent, "docs/.git/HEAD"}, map[did]string{
			{web, "node<sh", absent, "docs/.github"}: "docs/.github",
		}},
		{did{golangci, "go list<golangci-lint", absent, cached}, map[did]string{
			{golangci, "sh<golangci-lint", absent, cached}:                 cached,
			{golangci, "go list<golangci-lint", absent, "docs/home/me/4b"}: "docs/home/me/4b",
		}},
		{did{web, "git status<go build", asked, "docs/notes.txt"}, map[did]string{
			{web, "git diff<go build", asked, "docs/notes.txt"}: "docs/notes.txt",
		}},
		{did{web, "git log<go build", read, ".git/HEAD"}, map[did]string{
			{web, "git grep<sh", read, ".git/HEAD"}:    everyFile,
			{web, "git archive<sh", read, ".git/HEAD"}: everyFile,
		}},
		{did{native, "node<expo", listed, "ios"}, map[did]string{
			{native, "node<expo", read, "ios/a.txt"}:   "ios/a.txt",
			{native, "node<expo", absent, "ios/b.txt"}: "ios/b.txt",
			{native, "node<vitest", listed, "ios"}:     "ios/" + newFile,
			{web, "node<expo", listed, "ios"}:          "ios/" + newFile,
		}},
		{did{native, "esbuild<node", listed, "."}, map[did]string{
			{native, "node<node", listed, "."}:      newFile + ".go",
			{native, "esbuild<node", listed, "llm"}: "llm/" + newFile + ".go",
		}},
		{did{web, "node<vitest", listed, "appwire-client"}, map[did]string{
			{web, "node<vitest", listed, "llm"}:               "llm/" + newFile + ".go",
			{native, "node<vitest", listed, "appwire-client"}: "appwire-client/" + newFile + ".go",
		}},
		{did{native, "make<bash", listed, "."}, map[did]string{
			{native, "make<bash", listed, "llm"}: "llm/" + newFile + ".go",
			{native, "bash", listed, "."}:        newFile + ".go",
		}},
	} {
		tr := traced(t, extra)
		if got := tr.judged(t, tc.left); len(got) != 0 || len(tr.harmless) == 0 {
			t.Errorf("%+v: reported %v, left out by %d kinds", tc.left, got, len(tr.harmless))
		}
		for kind := range tr.harmless {
			covered[kind] = true
		}
		for n, file := range tc.beside {
			got := traced(t, extra, "llm").judged(t, n)
			if !slices.ContainsFunc(got, func(f touch) bool { return f.file == file }) {
				t.Errorf("%+v: reported %v, which leaves out %s", n, got, file)
			}
		}
	}
	for i := range harmlessKinds {
		if !covered[&harmlessKinds[i]] {
			t.Errorf("no case shows what this leaves out: %s", harmlessKinds[i].what)
		}
	}
}
