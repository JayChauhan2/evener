package gate

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/internal/devtool/filetrace"
)

// tracer runs lanes as ci.yml does, watches every file they touch, and holds
// each against what the rules say the lane reads. A file that a lane read and
// no rule counts is one whose change would let an earlier result of the lane
// stand when it should not.
type tracer struct {
	*analysis
	tree *reach.Tree
	root string
	// gitDirs hold the checkout's index, its history and its settings.
	gitDirs []string
	// goCache is the go command's build cache.
	goCache string
	// scratch holds the steps' scripts and what they print.
	scratch string
	report  io.Writer
	// tested are the folders whose tests the lane has run.
	tested map[string]bool
	// counted are the files it touched that the rules count for it, and harmless
	// says how many of the others each kind leaves out.
	counted  map[string]bool
	harmless map[*harmlessKind]int
}

// traceCommand traces the lanes that names says, and fails unless each of them
// passed, touched nothing the rules do not count, and skipped no test that
// runs without the tracer.
func traceCommand(repo, names string, report io.Writer) (err error) {
	lanes, err := lanesNamed(names)
	if err != nil {
		return err
	}
	t := &tracer{report: report}
	if t.root, err = filepath.Abs(repo); err != nil {
		return err
	}
	if t.root, err = filepath.EvalSymlinks(t.root); err != nil {
		return err
	}
	if t.analysis, err = analyze(t.root, "HEAD"); err != nil {
		return err
	}
	if t.tree, err = reach.ReadTree(t.root, "HEAD"); err != nil {
		return err
	}
	for _, args := range [][]string{{"--absolute-git-dir"}, {"--path-format=absolute", "--git-common-dir"}} {
		dir, err := git(t.root, append([]string{"rev-parse"}, args...)...)
		if err != nil {
			return err
		}
		t.gitDirs = append(t.gitDirs, strings.TrimSpace(dir))
	}
	cache, err := output(t.root, "go", "env", "GOCACHE")
	if err != nil {
		return err
	}
	t.goCache = strings.TrimSpace(string(cache))
	if t.scratch, err = os.MkdirTemp("", "evener-gate-trace-"); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(t.scratch)) }()
	var failures []error
	for _, l := range lanes {
		if err := t.trace(l); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", l.ID(), err))
		}
	}
	return errors.Join(failures...)
}

// trace runs every step of every job of the lane.
func (t *tracer) trace(l reach.Lane) error {
	steps, err := t.stepsOf(l)
	if err != nil {
		return err
	}
	t.tested, t.counted, t.harmless = map[string]bool{}, map[string]bool{}, map[*harmlessKind]int{}
	var failures []error
	uncounted := map[touch]bool{}
	for _, s := range steps {
		ran, err := t.run(s)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", s.name, err))
		}
		if ran.seen == nil {
			continue
		}
		// What a step read before it failed counts too.
		for _, found := range t.uncounted(l, ran.seen) {
			uncounted[found] = true
		}
		if err != nil {
			continue
		}
		left, err := t.skippedOnlyHere(l, s, ran)
		failures = append(failures, err)
		for _, test := range left {
			failures = append(failures, fmt.Errorf("%s skips under the tracer and runs without it, so nobody saw what it reads", test))
		}
	}
	for _, found := range slices.SortedFunc(maps.Keys(uncounted), touch.compare) {
		failures = append(failures, fmt.Errorf("%s, which no rule counts for the lane", found))
	}
	if len(t.counted) == 0 && errors.Join(failures...) == nil {
		failures = append(failures, errors.New("it touched no file that the rules count for the lane, so the tracer saw nothing"))
	}
	if _, err := fmt.Fprintf(t.report, "%s: touched %d files that the rules count for it\n", l.ID(), len(t.counted)); err != nil {
		return err
	}
	for i := range harmlessKinds {
		if n := t.harmless[&harmlessKinds[i]]; n > 0 {
			if _, err := fmt.Fprintf(t.report, "%s: left out %d: %s\n", l.ID(), n, harmlessKinds[i].what); err != nil {
				return err
			}
		}
	}
	return errors.Join(failures...)
}

// newFile stands for a file someone adds to a folder.
const newFile = "input-trace-new-file"

// touch is one program's touch of a path, a change to which it would see.
type touch struct {
	lane, file string
	// added is set where the tree has no such file: the program looked for it,
	// or listed the folder that it would be in.
	added bool
	// program ran because starter started it.
	program, starter string
	how              filetrace.Touch
}

func (f touch) compare(other touch) int {
	return strings.Compare(f.program+"\n"+f.starter+"\n"+f.file, other.program+"\n"+other.starter+"\n"+other.file)
}

func (f touch) String() string {
	who := f.program
	if f.starter != "" {
		who += " (started by " + f.starter + ")"
	}
	switch base := path.Base(f.file); {
	case f.file == everyFile:
		return who + " asked git which files there are"
	case base == newFile:
		return who + " lists " + path.Dir(f.file) + ", where a new file could be"
	case base == newFile+".go":
		return who + " lists " + path.Dir(f.file) + ", where a new Go file could be"
	case f.added:
		return who + " looked for " + f.file
	}
	return who + " read " + f.file
}

// everyFile stands for the whole list of files. The rules place it as a
// document that nothing names, which only a lane that reads every file reads.
const everyFile = "docs/input-trace-any-file"

// uncounted are the touches of a run that no rule counts for the lane and no
// kind of harmless touch covers.
func (t *tracer) uncounted(l reach.Lane, seen *filetrace.Trace) []touch {
	for dir := range seen.Tests {
		if rel, ok := t.inCheckout(dir); ok {
			t.tested[rel] = true
		}
	}
	at := slices.IndexFunc(catalog, func(c reach.Lane) bool { return c.ID() == l.ID() })
	var found []touch
	for name, programs := range seen.Touched {
		for who, how := range programs {
			program, starter, _ := strings.Cut(who, "<")
			f := touch{lane: l.ID(), program: program, starter: starter, how: how}
			for _, f := range t.visible(f, name) {
				if t.ws.LanesReading(reach.Change{Path: f.file})[at] {
					t.counted[f.file] = true
					continue
				}
				if kind := t.harmlessKind(f); kind != nil {
					t.harmless[kind]++
					continue
				}
				found = append(found, f)
			}
		}
	}
	return found
}

// visible are the changes that a program would see by touching name as f says:
// a file of the tree that it read or asked about, one it looked for in vain, or
// one added to a folder it listed.
func (t *tracer) visible(f touch, name string) []touch {
	at := func(file string, added bool) touch {
		f.file, f.added = file, added
		return f
	}
	if slices.ContainsFunc(t.gitDirs, func(dir string) bool { return name == dir || strings.HasPrefix(name, dir+"/") }) {
		if strings.HasPrefix(f.program, "git ") || path.Base(name) == "index" && f.how&filetrace.Read != 0 {
			return []touch{at(everyFile, true)}
		}
		return nil
	}
	file, ok := t.inCheckout(name)
	if !ok {
		return nil
	}
	tracked := t.tree.Blob(file) != ""
	switch {
	case tracked && f.how&(filetrace.Read|filetrace.Asked) != 0:
		return []touch{at(file, false)}
	case !tracked && f.how&filetrace.Listed != 0 && (file == "." || t.tree.Has(file)):
		return []touch{at(path.Join(file, newFile), true), at(path.Join(file, newFile+".go"), true)}
	case !tracked && f.how&filetrace.Absent != 0:
		// The lane may have made it since.
		if _, err := os.Lstat(name); err != nil {
			return []touch{at(file, true)}
		}
	}
	return nil
}

// inCheckout is the path of name within the checkout.
func (t *tracer) inCheckout(name string) (string, bool) {
	if name == t.root {
		return ".", true
	}
	return strings.CutPrefix(name, t.root+"/")
}
