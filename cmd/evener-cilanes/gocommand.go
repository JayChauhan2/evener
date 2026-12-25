package cilanes

import (
	"go/ast"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
)

// goCommand is one call of the go command in a test file.
type goCommand struct {
	// packages are the packages it names, as the file spells them; "." when it
	// names none.
	packages []string
	// readsTests reports a subcommand that reads the test files of the packages
	// it names, not only what they build from.
	readsTests bool
	// unknown reports that the file does not show which packages it names.
	unknown bool
}

var (
	// goSubcommandReadsTests holds the subcommands whose packages a file can
	// show, and whether each reads those packages' test files.
	goSubcommandReadsTests = map[string]bool{
		"build": false, "install": false, "run": false,
		"list": true, "test": true, "vet": true,
	}
	// goSubcommandsWithoutPackages read no package of the repository.
	goSubcommandsWithoutPackages = []string{"env", "help", "tool", "version"}
	// goFlagsWithValue take the next argument as their value. A flag missing
	// here makes its value look like a package that leads nowhere, which is
	// unknown, so an omission runs more lanes rather than fewer.
	goFlagsWithValue = []string{
		"-asmflags", "-bench", "-benchtime", "-blockprofile", "-buildmode", "-count", "-covermode",
		"-coverprofile", "-cpu", "-cpuprofile", "-exec", "-f", "-fuzz", "-fuzztime", "-gcflags", "-ldflags",
		"-memprofile", "-mod", "-o", "-outputdir", "-p", "-parallel", "-run", "-skip", "-tags", "-timeout",
	}
	// goFlagsNamingPlaces choose the packages or the directory they start from.
	goFlagsNamingPlaces = []string{"-C", "-coverpkg", "-modfile", "-overlay"}
)

// addGoCommands records which packages' tests a test file's go commands run,
// and marks its package as reading the whole tree when the file does not show
// that: a variable, or a literal that leads nowhere from the root, the module
// or the package, because it is a pattern or the command runs in some other
// directory. Production code that runs the go command runs it where its caller
// says, so only test files have go commands here, as for a listing or a walk.
func (ws *workspace) addGoCommands(file parsedFile, importDirs map[string]string, places map[string]bool) {
	pkg := ws.packages[file.dir]
	// follow reports whether a package name leads anywhere.
	follow := func(name string, readsTests bool) bool {
		dirs := pathCandidates(name, file.dir, ws.ModuleOf(file.dir))
		if dir, ok := importDirs[name]; ok {
			dirs = []string{dir}
		}
		leads := false
		for _, dir := range dirs {
			leads = leads || places[dir]
			if holder := path.Dir(dir); strings.HasSuffix(dir, ".go") && holder != "." {
				dir = holder
			}
			if readsTests && ws.packages[dir] != nil {
				pkg.runsTestsOf[dir] = true
			}
		}
		return leads
	}
	for _, cmd := range file.goCommands {
		if cmd.unknown {
			ws.wholeTreeTesters[file.dir] = true
			continue
		}
		for _, name := range cmd.packages {
			if name != "." {
				if !follow(name, cmd.readsTests) {
					ws.wholeTreeTesters[file.dir] = true
				}
				continue
			}
			// The package's own tests, unless the command runs in another
			// directory, which is then one the file names.
			if cmd.readsTests && file.setsDir {
				for _, name := range file.names {
					follow(name, true)
				}
			}
		}
	}
}

// goCommands finds the calls of the go command in a file, the program "go"
// and what follows it, in a call's arguments or a []string literal; and
// whether the file sets the directory of a command. The program is the literal,
// a Join that ends in it, a LookPath of it, or a name the file gives one of
// those.
func goCommands(f *ast.File) (commands []goCommand, setsDir bool) {
	named := map[string]bool{}
	name := func(lhs, value ast.Expr) {
		if ident, ok := lhs.(*ast.Ident); ok && isGoProgram(value, nil) {
			named[ident.Name] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, value := range n.Rhs {
				name(n.Lhs[i], value)
			}
			for _, lhs := range n.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				setsDir = setsDir || ok && sel.Sel.Name == "Dir"
			}
		case *ast.KeyValueExpr:
			key, ok := n.Key.(*ast.Ident)
			setsDir = setsDir || ok && key.Name == "Dir"
		case *ast.ValueSpec:
			for i, value := range n.Values {
				name(n.Names[i], value)
			}
		}
		return true
	})
	add := func(args []ast.Expr, runs, spread bool) {
		i := slices.IndexFunc(args, func(arg ast.Expr) bool { return isGoProgram(arg, named) })
		if i < 0 {
			return
		}
		if cmd, ok := parseGoCommand(args[i+1:], runs, spread); ok {
			commands = append(commands, cmd)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			switch callee, spread := calleeName(n), n.Ellipsis.IsValid(); {
			case callee == "Join" || callee == "LookPath":
			case isPackagesLoad(n):
				commands = append(commands, goCommandOn(n.Args[1:], spread, true, false))
			default:
				add(n.Args, callee == "Command" || callee == "CommandContext", spread)
			}
		case *ast.CompositeLit:
			add(n.Elts, false, false)
		}
		return true
	})
	return commands, setsDir
}

// parseGoCommand reads the arguments after the program. runs reports that the
// call starts the program for certain, and spread that its last argument is a
// slice of arguments; without either, only a subcommand says that a "go" is
// the program and not a word.
func parseGoCommand(args []ast.Expr, runs, spread bool) (goCommand, bool) {
	unknown := goCommand{unknown: true}
	if len(args) == 0 {
		return unknown, runs
	}
	subcommand, literal := literalPath(args[0])
	readsTests, known := goSubcommandReadsTests[subcommand]
	switch {
	case slices.Contains(goSubcommandsWithoutPackages, subcommand):
		return goCommand{}, false
	case !literal:
		return unknown, runs || spread
	case !known:
		return unknown, runs
	}
	return goCommandOn(args[1:], spread, readsTests, subcommand == "run"), true
}

// goCommandOn reads the packages among a subcommand's arguments. runsPackage
// reports that what follows the package is the program's own.
func goCommandOn(args []ast.Expr, spread, readsTests, runsPackage bool) goCommand {
	unknown := goCommand{unknown: true}
	if spread {
		return unknown
	}
	cmd := goCommand{readsTests: readsTests}
	for ; len(args) > 0; args = args[1:] {
		if flag, ok := leadingFlag(args[0]); ok {
			flag, _, joined := strings.Cut(strings.Replace(flag, "--", "-", 1), "=")
			if slices.Contains(goFlagsNamingPlaces, flag) {
				return unknown
			}
			if flag == "-args" {
				break
			}
			if !joined && slices.Contains(goFlagsWithValue, flag) && len(args) > 1 {
				args = args[1:]
			}
			continue
		}
		pkg, ok := literalPath(args[0])
		if !ok {
			return unknown
		}
		cmd.packages = append(cmd.packages, pkg)
		if runsPackage && !strings.HasSuffix(pkg, ".go") {
			break
		}
	}
	if len(cmd.packages) == 0 {
		cmd.packages = []string{"."}
	}
	return cmd
}

func isGoProgram(e ast.Expr, named map[string]bool) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return named[e.Name]
	case *ast.CallExpr:
		if callee := calleeName(e); (callee != "Join" && callee != "LookPath") || len(e.Args) == 0 {
			return false
		}
		return isGoProgram(e.Args[len(e.Args)-1], nil)
	}
	s, ok := literalPath(e)
	return ok && s == "go"
}

// isPackagesLoad reports a call of golang.org/x/tools/go/packages.Load, which
// runs go list on the patterns after its first argument.
func isPackagesLoad(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Load" || len(call.Args) == 0 {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "packages"
}

func calleeName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel.Name
	case *ast.Ident:
		return fun.Name
	}
	return ""
}

// literalPath is a string literal's value, or that of a Join of literals.
func literalPath(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.CallExpr:
		if calleeName(e) != "Join" || len(e.Args) == 0 {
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
		return strings.Join(parts, "/"), true
	}
	return "", false
}

// leadingFlag is the literal that starts an argument, when it makes the
// argument a flag; what the file adds to it is the flag's value.
func leadingFlag(e ast.Expr) (string, bool) {
	for {
		sum, ok := e.(*ast.BinaryExpr)
		if !ok {
			break
		}
		e = sum.X
	}
	s, ok := literalPath(e)
	return s, ok && strings.HasPrefix(s, "-")
}
