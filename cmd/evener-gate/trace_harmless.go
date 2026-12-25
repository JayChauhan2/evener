package gate

import (
	"bytes"
	"path"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/internal/devtool/filetrace"
)

// harmlessKind is one kind of touch through which no change can let a lane pass
// that should have failed, though no rule counts the file for the lane.
type harmlessKind struct {
	// what says what the kind is and why it is harmless.
	what   string
	covers func(*tracer, touch) bool
}

// harmlessKinds are all of them. Each names the programs it is about and, where
// only one lane shows it, the lane. Whatever none of them covers is reported.
var harmlessKinds = []harmlessKind{
	{
		// A test file whose package clause or imports do not parse stops every
		// command that loads the package. It stops the lanes that run the
		// package's tests too, and a change to the file runs those.
		"tests of a package that the lane only loads: the go command reads what a test file imports and compiles it only to run it",
		func(t *tracer, f touch) bool {
			return f.ofTree() && strings.HasSuffix(f.file, "_test.go") && !t.tested[path.Dir(f.file)] &&
				(f.by("go list", "go build", "go install", "go run", "go test") || f.by("go vet") && f.only(filetrace.Asked))
		},
	},
	{
		"files that Go does not build: the go command asks for the size and time of all that lies in a folder, and opens what it builds",
		func(_ *tracer, f touch) bool {
			return f.ofTree() && f.byGo() && f.only(filetrace.Asked) && !builtByGo(f.file)
		},
	},
	{
		// Beside Go source, the rules count it for every lane.
		"C source in a folder without Go source: that is no package, and the go command reads no more than the file's build line",
		func(_ *tracer, f touch) bool {
			return f.ofTree() && f.byGo() && f.only(filetrace.Read|filetrace.Asked) && slices.Contains(reach.CompiledIntoGo, path.Ext(f.file))
		},
	},
	{
		"Go files whose build line says ignore: they are in no package",
		func(t *tracer, f touch) bool {
			if !f.ofTree() || !f.byGo() || !f.only(filetrace.Read|filetrace.Asked) || path.Ext(f.file) != ".go" {
				return false
			}
			source, err := t.tree.ReadFile(f.file)
			return err == nil && bytes.HasPrefix(source, []byte("//go:build ignore\n"))
		},
	},
	{
		"new files that Go does not build: the go command lists a folder to find source and what a pattern embeds",
		func(t *tracer, f touch) bool {
			return f.isNew("") && f.byGo() && !t.ws.Embeds(f.file)
		},
	},
	{
		// Source that stops the list also fails static-build, which every change
		// to Go source runs. The rules count a new package for the lane that
		// would test it.
		"Go source of packages that the test scripts list: they look for the lane's own share, which the folders' names decide",
		func(_ *tracer, f touch) bool {
			job, _, _ := strings.Cut(f.lane, "/")
			return slices.Contains([]string{"race-root-parts", "race-module-shards", "tests-parts"}, job) &&
				f.by("go list") && f.starter == "bash" && path.Ext(f.file) == ".go" &&
				(f.isNew(".go") || f.ofTree() && f.only(filetrace.Read|filetrace.Asked))
		},
	},
	{
		"new files other than Go where fuzz-checks looks for fuzz targets: those are in Go files",
		func(_ *tracer, f touch) bool {
			return f.lane == "fuzz-checks" && f.isNew("") && f.by("bin") && f.starter == "go run"
		},
	},
	{
		"files other than Go where lint-tagged runs git grep: it searches Go files, and every one of those counts for the lane",
		func(_ *tracer, f touch) bool {
			return f.lane == "lint-tagged" && (f.isNew("") || f.file == everyFile) && f.by("git grep") && f.starter == "bash"
		},
	},
	{
		"what git ignores: git grep asks, and it matters only for files git does not track, of which a CI checkout has none",
		func(_ *tracer, f touch) bool { return f.by("git grep") && path.Base(f.file) == ".gitignore" },
	},
	{
		"names that git cannot track: a tree never has a .git below its root",
		func(_ *tracer, f touch) bool {
			return f.added && slices.Contains(strings.Split(f.file, "/"), ".git")
		},
	},
	{
		"the go command's own cache, looked for below a package's folder: go list joins the two when a package has cgo or a generated file",
		func(t *tracer, f touch) bool {
			return f.added && f.by("go list") && strings.Contains("/"+f.file, t.goCache+"/")
		},
	},
	{
		"what git status and git describe compare with the commit: a CI checkout is clean, whatever is in it",
		func(_ *tracer, f touch) bool { return f.file != everyFile && f.by("git status", "git describe") },
	},
	{
		"commits, branches and settings of git: these commands name no file of the tree",
		func(_ *tracer, f touch) bool {
			return f.file == everyFile && f.by("git status", "git describe", "git cat-file", "git config", "git for-each-ref", "git log",
				"git ls-remote", "git remote", "git rev-parse", "git worktree")
		},
	},
	{
		"new files where Expo lists every folder of the repository: it opens those that the app's source names, and the rules count them",
		func(_ *tracer, f touch) bool {
			return f.lane == "native" && (f.isNew("") || f.isNew(".go")) && f.by("node") && f.starter == "expo"
		},
	},
	{
		"new Go files at the root, which esbuild lists to resolve an import: it resolves no name to a Go file",
		func(_ *tracer, f touch) bool {
			return f.lane == "native" && f.file == newFile+".go" && f.by("esbuild") && f.starter == "node"
		},
	},
	{
		"new Go files beside appwire-client/typescript, where vitest, and the script test that asks it for its files, look for test files: they are TypeScript",
		func(_ *tracer, f touch) bool {
			return f.lane == "web-unit" && f.file == "appwire-client/"+newFile+".go" && f.by("node") && (f.starter == "vitest" || f.starter == "node")
		},
	},
	{
		"new Go files at the root, which make lists to look for the files its targets name",
		func(_ *tracer, f touch) bool {
			return f.file == newFile+".go" && f.by("make") && f.starter == "bash"
		},
	},
}

func (t *tracer) harmlessKind(f touch) *harmlessKind {
	for i := range harmlessKinds {
		if harmlessKinds[i].covers(t, f) {
			return &harmlessKinds[i]
		}
	}
	return nil
}

func (f touch) by(programs ...string) bool { return slices.Contains(programs, f.program) }

func (f touch) byGo() bool {
	return f.by("go list", "go build", "go install", "go run", "go test", "go vet")
}

func (f touch) ofTree() bool { return !f.added }

// isNew reports a file that could be added, with that ending, to a folder the
// program listed.
func (f touch) isNew(ending string) bool {
	return f.added && f.file != everyFile && path.Base(f.file) == newFile+ending
}

// only reports that the program did nothing else.
func (f touch) only(how filetrace.Touch) bool { return f.how&^how == 0 }

// builtByGo reports a file that the go command compiles, or that says how to.
func builtByGo(file string) bool {
	return path.Ext(file) == ".go" || slices.Contains(reach.CompiledIntoGo, path.Ext(file)) ||
		slices.Contains([]string{"go.mod", "go.sum", "go.work", "go.work.sum"}, path.Base(file))
}
