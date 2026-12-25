package gate

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

// workspace is the Go side of the repository: the go.work modules and, for
// each package, the packages and paths it depends on.
type workspace struct {
	cilanes.Modules
	packages map[string]*goPackage
	// wholeTreeTesters are packages whose tests may read the whole repository:
	// they list its tracked files, walk from its root, or run the go command
	// on packages their source does not spell out. No name says which files
	// they read, so every change reaches them.
	wholeTreeTesters map[string]bool
	// goNamedByTypeScript are the ends of the paths of the Go files that
	// TypeScript-tree code names, such as tests that read Go source to pin its
	// constants.
	goNamedByTypeScript []string
	// namedByTypeScript are the files and directories of read trees, and the
	// directories a glob for those or for Go files searches, that
	// TypeScript-tree code names.
	namedByTypeScript map[string]bool
	// linked are the paths the tree's symbolic links lead to, and its links
	// and submodules themselves. A link gives its target a second path the
	// other rules do not know, and a submodule's files are not in the tree.
	linked map[string]bool

	// embeds are the //go:embed patterns of every package.
	embeds []embedPattern
	// builders index the packages by what their build names, and testers by
	// what only their tests name.
	builders, testers dependents
	// testRunners index the packages by those that tests of theirs name which
	// run the tests of packages.
	testRunners dependents
	// lanesOf holds the answers lanesWhere has worked out.
	lanesOf map[string][]bool
}

// readTreeLiteral matches a quoted string that holds the path of a read tree
// or ends in a document, whatever comes before that path: TypeScript builds
// such paths from template strings and climbs of any depth.
var readTreeLiteral = regexp.MustCompile("[\"'`](?:[^\"'`\\s]*?/)??((?:" + strings.Join(readTrees, "|") + ")/[^\"'`\\s?]*|[^\"'`\\s/]+\\.md)(?:\\?[a-z]+)?[\"'`]")

// readTreeJoin matches a call that joins a read tree's bare name into a path.
// Alone, a name such as "docs" is a common word.
var readTreeJoin = regexp.MustCompile("(?:join|resolve|URL)\\((?:[^()]|\\([^()]*\\))*?[\"'`](" + strings.Join(readTrees, "|") + ")[\"'`]")

// readsFiles matches TypeScript source that can read a file it does not
// import, and globsFiles source that can read those a pattern matches.
var (
	readsFiles = regexp.MustCompile("[\"'`](?:node:)?(?:fs|child_process|glob)(?:/promises)?[\"'`]|import\\.meta\\.glob")
	globsFiles = regexp.MustCompile(`\bglob|ls-files`)
)

// goEnding is how the path of a Go file ends that source names. The rest may
// be in other strings that are joined to this one, or be put into a template,
// so a bare "x.go" names every file of that name.
func goEnding(name string) string {
	ending := name[strings.LastIndex(name, "}")+1:]
	if ending == name || strings.HasPrefix(ending, "/") {
		return path.Clean("/" + ending)
	}
	return ending
}

// readTypeScript finds the Go files and the read-tree paths TypeScript-tree
// source names. A path that breaks off at the read tree itself ("docs/" or
// `docs/${name}`) names all of it in source that reads files, one that breaks
// off in a file's name (`docs/on-${name}.md`) names its directory, and a glob
// names the directory it searches in source that globs them.
func readTypeScript(data []byte) (sourceFacts, error) {
	var facts sourceFacts
	// Searching for a plain string first spares most files the patterns.
	find := func(pattern *regexp.Regexp, parts ...string) (found []string) {
		if slices.ContainsFunc(parts, func(part string) bool { return bytes.Contains(data, []byte(part)) }) {
			for _, m := range pattern.FindAllSubmatch(data, -1) {
				found = append(found, string(m[1]))
			}
		}
		return found
	}
	goFiles, names := find(cilanes.GoFileLiteral, ".go"), find(readTreeJoin, readTrees...)
	inTrees := find(readTreeLiteral, append([]string{".md"}, readTrees...)...)
	if len(goFiles)+len(names)+len(inTrees) == 0 {
		return facts, nil
	}
	for _, named := range goFiles {
		if strings.Contains(named, "*") {
			names = append(names, named)
		} else {
			facts.GoEndings = append(facts.GoEndings, goEnding(named))
		}
	}
	reads := readsFiles.Match(data)
	for _, named := range inTrees {
		named, _, inTemplate := strings.Cut(named, "${")
		if inTemplate && !strings.HasSuffix(named, "/") {
			named = path.Dir(named)
		}
		if reads || !slices.Contains(readTrees, path.Clean(named)) {
			names = append(names, named)
		}
	}
	if reads && globsFiles.Match(data) {
		for i, name := range names {
			names[i] = globDir(name)
		}
	}
	facts.Names = names
	return facts, nil
}

// readNamedByTypeScript records what a TypeScript tree's source names,
// resolved from the naming file's directory, from its tree (where the tree's
// tests run), and from the repository root.
func (ws *workspace) readNamedByTypeScript(t *tree) error {
	var sources []string
	for _, file := range t.paths {
		if cilanes.TypeScriptTreeOf(file) != "" && slices.Contains(cilanes.TypeScriptSourceExts, path.Ext(file)) {
			sources = append(sources, file)
		}
	}
	facts, err := t.facts(readTypeScript, sources)
	if err != nil {
		return err
	}
	for _, file := range sources {
		ws.goNamedByTypeScript = append(ws.goNamedByTypeScript, facts[file].GoEndings...)
		for _, name := range facts[file].Names {
			for _, base := range []string{path.Dir(file), cilanes.TypeScriptTreeOf(file), "."} {
				if named := path.Join(base, name); !strings.HasPrefix(named, "../") {
					ws.namedByTypeScript[named] = true
				}
			}
		}
	}
	slices.Sort(ws.goNamedByTypeScript)
	ws.goNamedByTypeScript = slices.Compact(ws.goNamedByTypeScript)
	return nil
}

// goPackage is one package directory's dependencies, split as go test
// splits them: what the package builds from, which its importers build from
// too, and what only its own tests add.
type goPackage struct {
	dir         string
	build, test dependencies
	// testsRun are the packages named in those test files that run the tests of
	// packages.
	testsRun dependencies
}

// embedPattern is a //go:embed pattern in the package in dir, or in its tests alone.
type embedPattern struct {
	dir, pattern string
	inTests      bool
}

// takesIn reports whether the pattern matches file or a directory holding it,
// which is how go build picks what it embeds, Go source included.
func (e embedPattern) takesIn(file string) bool {
	for p := file; p != e.dir && cilanes.AtOrUnder(p, e.dir); p = path.Dir(p) {
		if matched, err := path.Match(path.Join(e.dir, e.pattern), p); matched && err == nil {
			return true
		}
	}
	return false
}

// dependencies are the package directories a set of Go files imports and
// every path they name: a test that builds ./cmd/evener depends on that
// command as surely as an import would, and one that reads a frontend file
// by path depends on that file.
type dependencies struct {
	paths map[string]bool
	// trees are directories named with a trailing /..., which cover every
	// package below them.
	trees map[string]bool
}

// dependents are package directories by a path, or by a /... tree, that they
// depend on.
type dependents struct{ byPath, byTree map[string][]string }

func (d *dependents) add(dir string, on dependencies) {
	for p := range on.paths {
		d.byPath[p] = append(d.byPath[p], dir)
	}
	for tree := range on.trees {
		d.byTree[tree] = append(d.byTree[tree], dir)
	}
}

// ofPackage are the packages that import the package in dir, or name it or a
// /... tree holding it.
func (d dependents) ofPackage(dir string) []string {
	found := slices.Clone(d.byPath[dir])
	for p := dir; ; p = path.Dir(p) {
		found = append(found, d.byTree[p]...)
		if p == "." {
			return found
		}
	}
}

// loadWorkspace reads go.work, the go.mod of each module it uses, and every
// Go file in the tree that is a workspace package's own source.
func loadWorkspace(t *tree) (*workspace, error) {
	workData, err := t.readFile("go.work")
	if err != nil {
		return nil, err
	}
	work, err := modfile.ParseWork("go.work", workData, nil)
	if err != nil {
		return nil, err
	}
	ws := &workspace{
		Foreign:           map[string]bool{},
		packages:          map[string]*goPackage{},
		wholeTreeTesters:  map[string]bool{},
		namedByTypeScript: map[string]bool{},
		linked:            map[string]bool{},
		builders:          dependents{map[string][]string{}, map[string][]string{}},
		testers:           dependents{map[string][]string{}, map[string][]string{}},
		testRunners:       dependents{map[string][]string{}, map[string][]string{}},
		lanesOf:           map[string][]bool{},
	}
	if err := ws.readLinks(t); err != nil {
		return nil, err
	}
	if err := ws.readNamedByTypeScript(t); err != nil {
		return nil, err
	}
	modulePaths := map[string]string{}
	for _, use := range work.Use {
		dir := path.Clean(use.Path)
		data, err := t.readFile(path.Join(dir, "go.mod"))
		if err != nil {
			return nil, err
		}
		modulePaths[dir] = modfile.ModulePath(data)
		ws.Used = append(ws.Used, dir)
	}
	slices.SortFunc(ws.Used, func(a, b string) int { return len(b) - len(a) })
	for _, file := range t.paths {
		if path.Base(file) == "go.mod" {
			if dir := path.Dir(file); !slices.Contains(ws.Used, dir) {
				ws.Foreign[dir] = true
			}
		}
	}

	var files []string
	for _, file := range t.paths {
		dir, ok := ws.PackageSource(file)
		if !ok {
			continue
		}
		files = append(files, file)
		if ws.packages[dir] == nil {
			ws.packages[dir] = &goPackage{dir: dir}
		}
	}
	factsOf, err := t.facts(readGo, files)
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		facts := factsOf[file]
		pkg := ws.packages[path.Dir(file)]
		deps := &pkg.build
		if strings.HasSuffix(file, "_test.go") {
			deps = &pkg.test
			if readsWholeTree(pkg.dir, facts) || ws.runsUnknownPackage(t, pkg.dir, facts) {
				ws.wholeTreeTesters[pkg.dir] = true
			}
			if facts.RunsTests {
				pkg.testsRun.add(sourceFacts{Names: facts.Names}, pkg.dir, ws.ModuleOf(pkg.dir), modulePaths)
			}
		}
		deps.add(facts, pkg.dir, ws.ModuleOf(pkg.dir), modulePaths)
		for _, pattern := range facts.Embeds {
			ws.embeds = append(ws.embeds, embedPattern{pkg.dir, pattern, strings.HasSuffix(file, "_test.go")})
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(ws.packages)) {
		ws.builders.add(dir, ws.packages[dir].build)
		ws.testers.add(dir, ws.packages[dir].test)
		ws.testRunners.add(dir, ws.packages[dir].testsRun)
	}
	return ws, nil
}

const (
	linkMode      = "120000"
	submoduleMode = "160000"
)

func (ws *workspace) readLinks(t *tree) error {
	for _, file := range t.paths {
		mode := t.files[file].mode
		if mode != linkMode && mode != submoduleMode {
			continue
		}
		ws.linked[file] = true
		if mode == linkMode {
			target, err := t.readFile(file)
			if err != nil {
				return err
			}
			ws.linked[path.Join(path.Dir(file), string(target))] = true
		}
	}
	return nil
}

// isLinked reports whether a link leads to file or to a directory holding
// it.
func (ws *workspace) isLinked(file string) bool {
	for p := file; ; p = path.Dir(p) {
		if ws.linked[p] {
			return true
		}
		if p == "." {
			return false
		}
	}
}

// importDir is the directory of an import path in one of the workspace's
// modules, whose paths modulePaths holds by directory. The package need not
// exist: what imports it depends on its being there.
func importDir(imported string, modulePaths map[string]string) (string, bool) {
	dir, longest := "", ""
	for moduleDir, modulePath := range modulePaths {
		if len(modulePath) > len(longest) && cilanes.AtOrUnder(imported, modulePath) {
			dir, longest = path.Join(moduleDir, strings.TrimPrefix(imported, modulePath)), modulePath
		}
	}
	return dir, longest != ""
}

// add resolves what one file of the package in dir imports and names.
func (d *dependencies) add(facts sourceFacts, dir, moduleDir string, modulePaths map[string]string) {
	if d.paths == nil {
		d.paths, d.trees = map[string]bool{}, map[string]bool{}
	}
	for _, imp := range facts.Imports {
		if imported, ok := importDir(imp, modulePaths); ok {
			d.paths[imported] = true
		}
	}
	for _, name := range facts.Names {
		if named, ok := importDir(name, modulePaths); ok {
			if tree, ok := strings.CutSuffix(named, "/..."); ok {
				d.trees[tree] = true
			} else {
				d.paths[named] = true
			}
			continue
		}
		name = globDir(name)
		for _, candidate := range pathCandidates(name, dir, moduleDir) {
			if tree, ok := strings.CutSuffix(candidate, "/..."); ok {
				d.trees[tree] = true
				continue
			}
			// A read tree's bare name is a common word, and means the
			// directory only in a file that can get to the root it is in.
			if candidate == path.Clean(strings.TrimPrefix(name, "/")) && slices.Contains(readTrees, candidate) && !namesRoot(dir, facts) {
				continue
			}
			d.paths[candidate] = true
			// A named Go file stands for its package, except at the
			// repository root, where "main.go" resolves from any
			// package's literal and names the root package by accident.
			if parent := path.Dir(candidate); strings.HasSuffix(candidate, ".go") && parent != "." {
				d.paths[parent] = true
			}
		}
	}
}

// readGo collects a Go file's imports and the paths it names: each
// string literal, the literal arguments of a Join call joined into one path
// (filepath.Join(root, "cmd", "evener-hub", "frontend") names the frontend,
// while its "frontend" alone names nothing), and its //go:embed patterns.
func readGo(data []byte) (sourceFacts, error) {
	var facts sourceFacts
	f, err := parser.ParseFile(token.NewFileSet(), "", data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return facts, err
	}
	name := func(s string) {
		facts.ListsFiles = facts.ListsFiles || s == "ls-files"
		facts.AsksTopLevel = facts.AsksTopLevel || strings.Contains(s, "--show-toplevel")
		if couldNamePath(s) {
			facts.Names = append(facts.Names, s)
		}
	}
	for _, spec := range f.Imports {
		if imp, err := strconv.Unquote(spec.Path.Value); err == nil {
			facts.Imports = append(facts.Imports, imp)
		}
	}
	var goPrograms map[string]bool
	if bytes.Contains(data, []byte("LookPath(")) {
		goPrograms = goProgramsIn(f)
	}
	joined := map[*ast.BasicLit]bool{}
	// No lane runs a benchmark, so what one walks is read by none.
	var benchmarkEnd token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.FuncDecl:
			if strings.HasPrefix(n.Name.Name, "Benchmark") {
				benchmarkEnd = n.End()
			}
		case *ast.CompositeLit:
			facts.runsGo(n.Elts, false, false, goPrograms)
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			facts.runsGo(n.Args, ok && strings.HasPrefix(sel.Sel.Name, "Command"), n.Ellipsis.IsValid(), goPrograms)
			if ok {
				switch sel.Sel.Name {
				case "Load":
					// golang.org/x/tools/go/packages.Load runs go list on the
					// patterns after its first argument.
					if from, ok := sel.X.(*ast.Ident); ok && from.Name == "packages" && len(n.Args) > 0 {
						facts.RunsTests = true
						facts.runsGoOn(n.Args[1:], n.Ellipsis.IsValid(), false)
					}
				case "Join":
					for _, run := range cilanes.JoinedLiteralRuns(n.Args, joined) {
						name(run)
					}
				case "Walk", "WalkDir":
					facts.Walks = facts.Walks || n.Pos() >= benchmarkEnd
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && !joined[n] {
				if s, err := strconv.Unquote(n.Value); err == nil {
					name(s)
				}
			}
		}
		return true
	})
	for _, group := range f.Comments {
		for _, comment := range group.List {
			directive, ok := ast.ParseDirective(comment.Slash, comment.Text)
			if !ok || directive.Tool != "go" || directive.Name != "embed" {
				continue
			}
			patterns, err := directive.ParseArgs()
			if err != nil {
				return facts, err
			}
			for _, pattern := range patterns {
				facts.Embeds = append(facts.Embeds, strings.TrimPrefix(pattern.Arg, "all:"))
			}
		}
	}
	slices.Sort(facts.Names)
	facts.Names = slices.Compact(facts.Names)
	return facts, nil
}

// goReads are the subcommands of go that take packages, and whether they read
// the packages' test files too.
var goReads = map[string]bool{"build": false, "install": false, "run": false, "list": true, "test": true, "vet": true}

// goReadsNone are the subcommands that take no package.
var goReadsNone = []string{"env", "help", "tool", "version"}

// goValues are the flags whose value is the next argument. The value of one
// that is not here looks like a package that is not there.
var goValues = []string{
	"-bench", "-benchtime", "-count", "-covermode", "-coverprofile", "-exec", "-f", "-gcflags", "-ldflags",
	"-o", "-overlay", "-p", "-parallel", "-run", "-skip", "-tags", "-timeout",
}

// runsGo reads what a call's arguments, or a list of strings, run with the go
// command. Only where they are a command, or spread is the last of them, can
// "go" stand before anything else.
func (facts *sourceFacts) runsGo(args []ast.Expr, isCommand, spread bool, goPrograms map[string]bool) {
	for i, arg := range args {
		if i+1 == len(args) || !isGoProgram(arg, goPrograms) {
			continue
		}
		subcommand, _ := literalPath(args[i+1])
		readsTests, takesPackages := goReads[subcommand]
		switch {
		case takesPackages:
			facts.RunsTests = facts.RunsTests || readsTests
			facts.runsGoOn(args[i+2:], spread, subcommand == "run")
		case (isCommand || spread) && !slices.Contains(goReadsNone, subcommand):
			facts.RunsAnyPackage = true
		}
	}
}

// runsGoOn reads the packages among a subcommand's arguments. After the first
// one come a program's own if it runs that. When the last argument is spread,
// what it holds is unknown.
func (facts *sourceFacts) runsGoOn(args []ast.Expr, spread, runsProgram bool) {
	facts.RunsAnyPackage = facts.RunsAnyPackage || spread
	for i := 0; i < len(args); i++ {
		if flag, ok := leftmostString(args[i]); ok && strings.HasPrefix(flag, "-") {
			switch name, _, _ := strings.Cut(flag, "="); {
			case name == "-C" || name == "-coverpkg":
				facts.RunsAnyPackage = true
			case slices.Contains(goValues, flag):
				i++
			}
			continue
		}
		name, ok := literalPath(args[i])
		if !ok || strings.Contains(name, "...") || slices.Contains([]string{"all", "cmd", "std"}, name) {
			facts.RunsAnyPackage = true
		} else {
			facts.RunsGoOn = append(facts.RunsGoOn, name)
		}
		if runsProgram {
			return
		}
	}
}

// isGoProgram reports whether an expression names the go command: a string or a
// Join that ends in it, or one of the variables that hold where it was found.
func isGoProgram(e ast.Expr, goPrograms map[string]bool) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return goPrograms[e.Name]
	case *ast.CallExpr:
		if isJoin(e) && len(e.Args) > 0 {
			return isGoProgram(e.Args[len(e.Args)-1], nil)
		}
	}
	program, ok := literalPath(e)
	return ok && path.Base(program) == "go"
}

// goProgramsIn are the variables a file assigns from LookPath("go").
func goProgramsIn(f *ast.File) map[string]bool {
	found := map[string]bool{}
	assigned := func(to, from ast.Expr) {
		call, isCall := from.(*ast.CallExpr)
		name, isName := to.(*ast.Ident)
		if !isCall || !isName || len(call.Args) != 1 {
			return
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "LookPath" && isGoProgram(call.Args[0], nil) {
			found[name.Name] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			assigned(n.Lhs[0], n.Rhs[0])
		case *ast.ValueSpec:
			if len(n.Values) > 0 {
				assigned(n.Names[0], n.Values[0])
			}
		}
		return true
	})
	return found
}

func isJoin(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Join"
}

// literalPath is a string literal, or the path a Join of string literals makes.
func literalPath(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, e.Kind == token.STRING && err == nil
	case *ast.CallExpr:
		if !isJoin(e) {
			return "", false
		}
		var parts []string
		for _, arg := range e.Args {
			part, ok := literalPath(arg)
			if !ok {
				return "", false
			}
			parts = append(parts, part)
		}
		return path.Join(parts...), true
	}
	return "", false
}

// leftmostString is the string literal an expression's value begins with.
func leftmostString(e ast.Expr) (string, bool) {
	for {
		sum, ok := e.(*ast.BinaryExpr)
		if !ok {
			return literalPath(e)
		}
		e = sum.X
	}
}

// globDir is the directory a glob pattern searches, or name itself when it is
// not a pattern in a named directory.
func globDir(name string) string {
	if i := strings.IndexAny(name, "*?["); i >= 0 {
		if slash := strings.LastIndex(name[:i], "/"); slash > 0 {
			return name[:slash]
		}
	}
	return name
}

// readsWholeTree reports whether a test file may read the whole repository:
// it names the repository root and lists or walks a directory. Naming the
// root alone says only where the paths the test names start, and those names
// already show what it reads; a listing or walk in a file that never names
// the root reads a temporary tree, not this repository. Production code that
// lists files lists the user's repository, so only tests count.
//
// The rule is per file and does not follow what a walk starts from, so a file
// that names the root and walks some other directory counts too, which runs
// more lanes rather than fewer. A test that names the root in one file and
// walks it from a helper in another is not seen.
func readsWholeTree(dir string, facts sourceFacts) bool {
	return (facts.Walks || facts.ListsFiles) && namesRoot(dir, facts)
}

// runsUnknownPackage reports whether a file may run the go command on a package
// its source does not tell: one it computes, or one that is not in the tree by
// that name, so that the command must run in some other directory. The name "."
// means the file's own package.
func (ws *workspace) runsUnknownPackage(t *tree, dir string, facts sourceFacts) bool {
	return facts.RunsAnyPackage || slices.ContainsFunc(facts.RunsGoOn, func(name string) bool {
		return path.Clean(name) != "." && !slices.ContainsFunc(pathCandidates(name, dir, ws.ModuleOf(dir)), t.has)
	})
}

// namesRoot reports whether a file can name the repository root: it is in
// the root package, where go test runs at the root; it names a chain of ".."
// that climbs from its package directory to the root; or it asks git for the
// top level of the checkout.
func namesRoot(dir string, facts sourceFacts) bool {
	if dir == "." || facts.AsksTopLevel {
		return true
	}
	return slices.ContainsFunc(facts.Names, func(s string) bool {
		if strings.Trim(strings.ReplaceAll(s, "..", ""), "/") != "" {
			return false
		}
		return path.Join(dir, s) == "."
	})
}

// couldNamePath reports whether a string could name a repository path.
func couldNamePath(s string) bool {
	return strings.TrimPrefix(s, "/") != "" && !strings.ContainsAny(s, " \t\n\x00")
}

// pathCandidates are the repository paths a string could name when a
// package in pkgDir uses it: relative to the repository root, where root
// package tests and repository-root helpers run; to the module root; and to
// the package directory, where go test runs. A leading "/" is dropped, since
// root+"/frontend" is the common spelling. The repository root itself names
// every path, and "." or ".." in a package's source is almost always
// something else, so a candidate that resolves to the root is dropped.
func pathCandidates(s, pkgDir, moduleDir string) []string {
	s = strings.TrimPrefix(s, "/")
	var out []string
	for _, base := range []string{".", moduleDir, pkgDir} {
		candidate := path.Join(base, s)
		if candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") || slices.Contains(out, candidate) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// affected returns the packages whose build a change reaches, and those
// whose tests it reaches. buildSeeds are packages whose build changed; a
// changed build reaches every package that depends on it, through imports and
// named paths. testSeeds are packages whose tests alone changed. A package's
// tests are reached when its build is, when they change, when they depend on a
// reached package's build, or when they run a reached package's tests.
func (ws *workspace) affected(buildSeeds, testSeeds []string) (built, tested map[string]bool) {
	built = map[string]bool{}
	for queue := slices.Clone(buildSeeds); len(queue) > 0; queue = queue[1:] {
		if dir := queue[0]; !built[dir] {
			built[dir] = true
			queue = append(queue, ws.builders.ofPackage(dir)...)
		}
	}
	tested = maps.Clone(built)
	for _, dir := range testSeeds {
		tested[dir] = true
	}
	for dir := range built {
		for _, tester := range ws.testers.ofPackage(dir) {
			tested[tester] = true
		}
	}
	for queue := slices.Collect(maps.Keys(tested)); len(queue) > 0; queue = queue[1:] {
		for _, runner := range ws.testRunners.ofPackage(queue[0]) {
			if !tested[runner] {
				tested[runner] = true
				queue = append(queue, runner)
			}
		}
	}
	return built, tested
}
