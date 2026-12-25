// Package inputaudit finds the files Go tests really depend on and holds them
// against the ones cmd/evener-cilanes says they do.
//
// The planner reads source: imports, embeds, and the paths string literals
// name. A path a test computes is invisible to it. The audit runs the test
// binary under a system-call trace, so it sees the path whatever built it. A
// file a test reads and the planner does not tie to it is a change CI would
// skip that test for.
package inputaudit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
	"primeradiant.com/evener/internal/devtool/gatesurface"
)

// Auditor audits the packages of one checkout.
type Auditor struct {
	root     string
	scratch  string
	declared *cilanes.Declared
	goEnv    map[string]string
	gitDirs  []string
	// tracked are the files git lists and, with a trailing slash, the
	// directories holding them.
	tracked map[string]bool
}

// Selection picks a package's tests by the regular expressions go test's -run
// and -skip take, and of those the Part-th of Parts when Parts is set.
type Selection struct {
	Run, Skip   string
	Part, Parts int
}

// GateTests is what the CI lanes run between them: the gate's surface and the
// hub integration tests, which one lane runs apart from it.
func GateTests() Selection {
	return Selection{Run: gatesurface.TestRun, Skip: gatesurface.FuzzTestSkip}
}

// Observation is what one run of a package's test binary, or of a lane's
// command, touched. The maps from path hold how it was touched: "r" its
// contents were read, "l" its entries were listed, "s" its existence or
// metadata was asked for, "a" it was looked for and absent, "w" the run wrote
// it. After a space come the programs that did, separated by ", ", and after a
// colon how each one did when that is not the whole of it: "rs go list<make:s,
// llm.test:r".
type Observation struct {
	// Lane is set, and Package empty, when a lane's command ran.
	Lane    string `json:"lane,omitempty"`
	Package string `json:"package,omitempty"`
	// Test is set when the process ran that test alone.
	Test       string  `json:"test,omitempty"`
	Seconds    float64 `json:"seconds"`
	CPUSeconds float64 `json:"cpu_seconds"`
	// Failure is how the process ended, when not cleanly.
	Failure string `json:"failure,omitempty"`
	// Output is the end of what a test process that failed printed.
	Output string `json:"output,omitempty"`
	Ran    int    `json:"ran"`
	// Failed and Skipped name the tests that did; what a skipped test would
	// have read is unobserved.
	Failed  []string `json:"failed,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	// Repo are the repository's paths, Git the ones under its git directory,
	// and Outside every other path but the toolchain's and the run's own.
	Repo     map[string]string `json:"repo,omitempty"`
	Git      map[string]string `json:"git,omitempty"`
	Outside  map[string]string `json:"outside,omitempty"`
	Programs []string          `json:"programs,omitempty"`
	// Left are the programs the process left running, which ended with it.
	Left    []string `json:"left,omitempty"`
	Network []string `json:"network,omitempty"`
	// Env are the variables the test process read through package os.
	Env []string `json:"env,omitempty"`
	// Unplaced are relative paths the trace could not resolve.
	Unplaced []string `json:"unplaced,omitempty"`
}

// New prepares to audit the checkout at repo. scratch is a directory the
// caller removes.
func New(ctx context.Context, repo, scratch string) (*Auditor, error) {
	// The kernel reports resolved paths, so the root must be one.
	root, err := filepath.Abs(repo)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return nil, err
	}
	a := &Auditor{root: root, scratch: scratch, goEnv: map[string]string{}, tracked: map[string]bool{}}
	if a.declared, err = cilanes.LoadDeclared(root); err != nil {
		return nil, err
	}
	env, err := output(ctx, root, "go", "env", "-json", "GOROOT", "GOMODCACHE", "GOCACHE", "GOPATH")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(env, &a.goEnv); err != nil {
		return nil, err
	}
	dirs, err := output(ctx, root, "git", "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	a.gitDirs = append(strings.Fields(string(dirs)), filepath.Join(root, ".git"))
	files, err := output(ctx, root, "git", "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	for file := range strings.SplitSeq(strings.TrimSuffix(string(files), "\x00"), "\x00") {
		a.tracked[file] = true
		for dir := path.Dir(file); dir != "." && !a.tracked[dir+"/"]; dir = path.Dir(dir) {
			a.tracked[dir+"/"] = true
		}
	}
	return a, nil
}

func output(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

// Packages lists the test packages the go list patterns match, by directory.
func (a *Auditor) Packages(ctx context.Context, patterns []string) ([]string, error) {
	args := append([]string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}"}, patterns...)
	out, err := output(ctx, a.root, "go", args...)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for dir := range strings.FieldsSeq(string(out)) {
		rel, err := filepath.Rel(a.root, dir)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, filepath.ToSlash(rel))
	}
	return dirs, nil
}

// Audit observes the selected tests of the package in dir, in one process or,
// with each, in one process a test. It hands report each process's observation
// with the findings in it as soon as it has them; the findings in what the
// test binary is built from come first, with no observation.
func (a *Auditor) Audit(ctx context.Context, dir string, selected Selection, each bool, report func(*Observation, []Finding)) error {
	compiled, err := a.compiledFindings(ctx, dir)
	if err != nil {
		return err
	}
	report(nil, compiled)
	b, err := a.build(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(b.path) }()
	if selected.Parts > 0 {
		tests, err := b.tests(ctx, selected)
		if err != nil {
			return err
		}
		if len(tests) == 0 {
			return nil
		}
		selected = Selection{Run: anyOf(tests), Skip: selected.Skip}
	}
	if !each {
		o, err := b.observe(ctx, "", selected)
		if err != nil {
			return err
		}
		found := a.findings(o)
		err = b.nameTests(ctx, selected, found)
		report(o, found)
		return errors.Join(err, o.incomplete())
	}
	tests, err := b.tests(ctx, selected)
	if err != nil {
		return err
	}
	var failures error
	for _, test := range tests {
		o, err := b.observe(ctx, test, Selection{Run: anyOf([]string{test})})
		if err != nil {
			return errors.Join(failures, err)
		}
		report(o, a.findings(o))
		failures = errors.Join(failures, o.incomplete())
	}
	return failures
}

// AuditLane observes the command a CI lane runs, in the caller's environment
// and from the repository root, with its output going to output.
func (a *Auditor) AuditLane(ctx context.Context, lane string, command []string, output io.Writer) (*Observation, []Finding, error) {
	if !a.declared.HasLane(lane) {
		return nil, nil, fmt.Errorf("no lane is named %s", lane)
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = a.root, output, output
	o := &Observation{Lane: lane}
	if err := a.trace(cmd, o, a.scratch); err != nil {
		return nil, nil, err
	}
	found, err := a.Judge(o)
	return o, found, err
}

// trace runs cmd and records in o what it touched and how it ended.
func (a *Auditor) trace(cmd *exec.Cmd, o *Observation, home string) error {
	started := time.Now()
	seen, err := runTraced(cmd)
	o.Seconds = time.Since(started).Seconds()
	if err != nil {
		return err
	}
	if seen.Exit != "exited with 0" {
		o.Failure = seen.Exit
	}
	o.Left = slices.Sorted(maps.Keys(seen.Left))
	if state := cmd.ProcessState; state != nil {
		o.CPUSeconds = (state.UserTime() + state.SystemTime()).Seconds()
	}
	a.place(o, seen, home)
	return nil
}

// incomplete is an error when the process did not end cleanly: a test that
// fails stops short of what it would have read next, and one that panics takes
// the tests after it along. A skipped test is named in the observation instead,
// since every host skips some.
func (o *Observation) incomplete() error {
	if o.Failure == "" {
		return nil
	}
	return fmt.Errorf("not observed in full: %s %s\n%s", o.Failure, strings.Join(o.Failed, " "), o.Output)
}

// binary is one package's built test binary.
type binary struct {
	auditor *Auditor
	dir     string
	path    string
	module  string
}

// build compiles the test binary of the package in dir, a repository path.
func (a *Auditor) build(ctx context.Context, dir string) (*binary, error) {
	abs := filepath.Join(a.root, filepath.FromSlash(dir))
	module, err := output(ctx, abs, "go", "list", "-f", "{{.Module.Dir}}", ".")
	if err != nil {
		return nil, err
	}
	b := &binary{auditor: a, dir: dir, module: strings.TrimSpace(string(module))}
	b.path = filepath.Join(a.scratch, strings.NewReplacer("/", "_", ".", "_").Replace(dir)+".test")
	if _, err := output(ctx, abs, "go", "test", "-c", "-o", b.path, "."); err != nil {
		return nil, err
	}
	return b, nil
}

// tests lists the package's selected top-level tests.
func (b *binary) tests(ctx context.Context, selected Selection) ([]string, error) {
	home := filepath.Join(b.auditor.scratch, "list")
	defer func() { _ = os.RemoveAll(home) }()
	env, err := b.auditor.env(home, b.dir)
	if err != nil {
		return nil, err
	}
	skip, err := regexp.Compile(selected.Skip)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, b.path, "-test.list="+selected.Run)
	cmd.Dir, cmd.Env = filepath.Join(b.auditor.root, filepath.FromSlash(b.dir)), env
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the tests of %s: %w", b.dir, err)
	}
	var tests []string
	for line := range strings.Lines(string(out)) {
		name := strings.TrimSpace(line)
		if topLevelTest.MatchString(name) && (selected.Skip == "" || !skip.MatchString(name)) {
			tests = append(tests, name)
		}
	}
	if selected.Parts > 0 {
		all := tests
		tests = nil
		for i := selected.Part - 1; i < len(all); i += selected.Parts {
			tests = append(tests, all[i])
		}
	}
	return tests, nil
}

// env is the environment the gate gives a test process: the caller's, with a
// private home, temp and XDG directory under home, Go's caches kept where
// they are, and the toolchain first on PATH, where go test puts it.
func (a *Auditor) env(home, dir string) ([]string, error) {
	set := map[string]string{
		"HOME": "home", "TMPDIR": "tmp", "XDG_CONFIG_HOME": "xdg-config",
		"XDG_CACHE_HOME": "xdg-cache", "XDG_STATE_HOME": "xdg-state",
	}
	for name, sub := range set {
		set[name] = filepath.Join(home, sub)
		if err := os.MkdirAll(set[name], 0o700); err != nil {
			return nil, err
		}
	}
	set["GOENV"] = filepath.Join(home, "go-env")
	if err := os.WriteFile(set["GOENV"], nil, 0o600); err != nil {
		return nil, err
	}
	set["GOPATH"], set["GOCACHE"], set["GOMODCACHE"] = a.goEnv["GOPATH"], a.goEnv["GOCACHE"], a.goEnv["GOMODCACHE"]
	set["PWD"] = filepath.Join(a.root, filepath.FromSlash(dir))
	set["PATH"] = filepath.Join(a.goEnv["GOROOT"], "bin") + string(os.PathListSeparator) + os.Getenv("PATH")
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, ok := set[name]
		return ok
	})
	for _, name := range slices.Sorted(maps.Keys(set)) {
		env = append(env, name+"="+set[name])
	}
	return env, nil
}

var (
	// topLevelTest tells a name from whatever TestMain prints.
	topLevelTest = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)
	ranTest      = regexp.MustCompile(`^--- (PASS|FAIL): (\S+)`)
	skippedTest  = regexp.MustCompile(`^\s*--- SKIP: (\S+)`)
	failedTest   = regexp.MustCompile(`^\s*--- FAIL: (\S+)`)
)

// observe runs the selected tests and reports what they touched. test names
// the run when it is one test alone.
func (b *binary) observe(ctx context.Context, test string, selected Selection) (*Observation, error) {
	a := b.auditor
	home := filepath.Join(a.scratch, "run")
	defer func() { _ = os.RemoveAll(home) }()
	env, err := a.env(home, b.dir)
	if err != nil {
		return nil, err
	}
	logs := filepath.Join(home, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return nil, err
	}
	testLog, outLog := filepath.Join(logs, "testlog"), filepath.Join(logs, "out")
	args := []string{
		"-test.paniconexit0", "-test.count=1", "-test.timeout=60m", "-test.v", "-test.testlogfile=" + testLog,
		"-test.run=" + selected.Run, "-test.skip=" + selected.Skip,
	}
	// The gate runs the root module's tests in full and the others' short.
	if b.module != a.root {
		args = append(args, "-test.short")
	}
	out, err := os.Create(outLog)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, b.path, args...)
	cmd.Dir, cmd.Env = filepath.Join(a.root, filepath.FromSlash(b.dir)), env
	cmd.Stdout, cmd.Stderr = out, out
	o := &Observation{Package: b.dir, Test: test}
	err = a.trace(cmd, o, home)
	_ = out.Close()
	if err != nil {
		return nil, err
	}
	if err := o.readResults(outLog); err != nil {
		return nil, err
	}
	if err := o.readEnv(testLog); err != nil {
		return nil, err
	}
	return o, nil
}

func eachLine(file string, do func(string)) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	in := bufio.NewReader(f)
	for {
		line, err := in.ReadString('\n')
		do(strings.TrimSuffix(line, "\n"))
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// maxOutput bounds the end of a failed run's output that its observation keeps.
const maxOutput = 8 << 10

func (o *Observation) readResults(file string) error {
	if o.Failure != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		o.Output = strings.ToValidUTF8(string(data[max(0, len(data)-maxOutput):]), "?")
	}
	return eachLine(file, func(line string) {
		if ranTest.MatchString(line) {
			o.Ran++
		}
		if m := skippedTest.FindStringSubmatch(line); m != nil {
			o.Skipped = append(o.Skipped, m[1])
		}
		if m := failedTest.FindStringSubmatch(line); m != nil {
			o.Failed = append(o.Failed, m[1])
		}
	})
}

// readEnv reads the variables from the log the testing package writes for go
// test's result cache.
func (o *Observation) readEnv(file string) error {
	names := map[string]bool{}
	err := eachLine(file, func(line string) {
		if name, ok := strings.CutPrefix(line, "getenv "); ok {
			names[name] = true
		}
	})
	o.Env = slices.Sorted(maps.Keys(names))
	// A process that dies before it reports leaves no log.
	if errors.Is(err, os.ErrNotExist) && o.Failure != "" {
		return nil
	}
	return err
}

// place sorts a trace's paths into the repository's, its git directory's and
// the rest, leaving out what the run made and what the toolchain pins decide.
func (a *Auditor) place(o *Observation, seen *trace, home string) {
	o.Repo, o.Git, o.Outside = map[string]string{}, map[string]string{}, map[string]string{}
	pinned := []string{home, a.scratch, a.goEnv["GOROOT"], a.goEnv["GOMODCACHE"], a.goEnv["GOCACHE"], a.goEnv["GOPATH"]}
	for _, name := range slices.Sorted(maps.Keys(seen.Paths)) {
		how := touchNote(seen.Paths[name], seen.By[name])
		if dir, ok := within(name, a.gitDirs); ok {
			rel, _ := filepath.Rel(dir, name)
			o.Git[rel] = how
			continue
		}
		if _, ok := within(name, []string{a.root}); ok {
			rel, _ := filepath.Rel(a.root, name)
			o.Repo[filepath.ToSlash(rel)] = how
			continue
		}
		if _, ok := within(name, pinned); !ok {
			o.Outside[name] = how
		}
	}
	for program := range seen.Programs {
		if program != "" {
			o.Programs = append(o.Programs, program)
		}
	}
	slices.Sort(o.Programs)
	o.Network = slices.Sorted(maps.Keys(seen.Network))
	o.Unplaced = slices.Sorted(maps.Keys(seen.Unplaced))
}

func within(name string, dirs []string) (string, bool) {
	for _, dir := range dirs {
		if name == dir || strings.HasPrefix(name, dir+string(filepath.Separator)) {
			return dir, true
		}
	}
	return "", false
}

func touchNote(how touchKind, by map[string]touchKind) string {
	var programs []string
	for _, program := range slices.Sorted(maps.Keys(by)) {
		if by[program] != how {
			program += ":" + kindLetters(by[program])
		}
		programs = append(programs, program)
	}
	return kindLetters(how) + " " + strings.Join(programs, ", ")
}

func kindLetters(how touchKind) string {
	letters := []byte{}
	for i, letter := range []byte("rlsaw") {
		if how&(1<<i) != 0 {
			letters = append(letters, letter)
		}
	}
	return string(letters)
}
