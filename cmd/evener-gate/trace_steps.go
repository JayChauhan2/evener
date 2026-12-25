package gate

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/internal/devtool/filetrace"
)

// traceStep is one command of a lane, as ci.yml gives it.
type traceStep struct {
	name, script string
	// dir is where it runs, from the root.
	dir string
	env []string
	// untraced steps run without the tracer.
	untraced bool
}

// These steps, by name, are not traced. None reads a file that a rule must count
// for the lane: they fetch what .tool-versions or a lock file pins, and those
// count.
var (
	// The trace workflow does these itself, since they hand on a path or a cache
	// key in files that GitHub reads between steps.
	doneByWorkflow = []string{"Resolve golangci-lint cache", "Install golangci-lint"}
	// These ask sudo for rights, which it does not give a program under strace.
	needSudo = []string{"Install Playwright Chromium"}
)

// setupActions are the actions that prepare a lane's job or keep what it left.
// The trace workflow prepares its own. A lane that uses another cannot be
// traced until someone has looked at what that one does.
var setupActions = []string{
	"actions/cache", "actions/cache/restore", "actions/cache/save", "actions/checkout", "actions/setup-go", "actions/setup-node", "actions/upload-artifact",
	"./.github/actions/enforcing-sandbox", "./.github/actions/go-cache-restore", "./.github/actions/go-cache-save", "./.github/actions/setup-toolchain",
}

// traceEvent is the event the lanes' conditions see. The steps that only main's
// pushes or pull requests have are not what a lane's result stands for.
const traceEvent = "schedule"

// stepsOf are the steps of every job of the lane, in order. A step this cannot
// work out is an error, so that the trace never covers less than the lane does.
func (t *tracer) stepsOf(l reach.Lane) ([]traceStep, error) {
	job := t.jobs[l.Job]
	for _, key := range []string{"container", "defaults", "env", "services"} {
		if _, ok := job[key]; ok {
			return nil, fmt.Errorf("%s: the tracer does not know the %s of %s", workflowFile, key, l.Job)
		}
	}
	cells, err := matrixValues(l.Job, job)
	if err != nil {
		return nil, err
	}
	var steps []traceStep
	for _, cell := range slices.Sorted(maps.Keys(cells)) {
		if l.Cell != "" && l.Cell != cell {
			continue
		}
		values := cells[cell]
		values["github.event_name"] = traceEvent
		values["env.GO_BUILD_CACHE_DIR"] = t.goCache
		listed, _ := job["steps"].([]any)
		for _, listed := range listed {
			step, _ := listed.(map[string]any)
			s, err := readStep(step, values)
			if err != nil {
				return nil, fmt.Errorf("%s: %s: %w", workflowFile, l.Job, err)
			}
			if s != nil {
				steps = append(steps, *s)
			}
		}
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("%s: %s has no step to trace", workflowFile, l.ID())
	}
	return steps, nil
}

// matrixValues are the values of a job's matrix by cell, under the names that
// expressions give them.
func matrixValues(id string, job map[string]any) (map[string]map[string]string, error) {
	strategy, _ := job["strategy"].(map[string]any)
	matrix, _ := strategy["matrix"].(map[string]any)
	var spelled []string
	for axis := range matrix {
		if axis != "exclude" {
			spelled = append(spelled, "matrix."+axis+"=${{ matrix."+axis+" }}")
		}
	}
	names, err := displayNames(id, map[string]any{"name": strings.Join(spelled, "\n"), "strategy": strategy})
	if err != nil {
		return nil, err
	}
	cells := map[string]map[string]string{}
	for cell, spelled := range names {
		cells[cell] = map[string]string{}
		for line := range strings.SplitSeq(spelled, "\n") {
			if name, value, ok := strings.Cut(line, "="); ok {
				cells[cell][name] = value
			}
		}
	}
	return cells, nil
}

// readStep is the step as it runs where the expressions have these values, or
// nil when it does not run or is not the lane's own.
func readStep(step map[string]any, values map[string]string) (*traceStep, error) {
	if uses, ok := step["uses"].(string); ok {
		if action, _, _ := strings.Cut(uses, "@"); !slices.Contains(setupActions, action) {
			return nil, fmt.Errorf("the tracer does not know the action %s", uses)
		}
		return nil, nil
	}
	name, _ := step["name"].(string)
	if slices.Contains(doneByWorkflow, name) {
		return nil, nil
	}
	for key := range step {
		if !slices.Contains([]string{"env", "id", "if", "name", "run", "timeout-minutes", "working-directory"}, key) {
			return nil, fmt.Errorf("%s: the tracer does not know %q", name, key)
		}
	}
	if condition, ok := step["if"].(string); ok {
		if holds, err := evaluate(condition, values); err != nil || !holds {
			return nil, err
		}
	}
	script, _ := step["run"].(string)
	dir, _ := step["working-directory"].(string)
	s := &traceStep{untraced: slices.Contains(needSudo, name)}
	texts := []struct {
		into *string
		text string
	}{{&s.name, name}, {&s.script, script}, {&s.dir, dir}}
	env, _ := step["env"].(map[string]any)
	s.env = make([]string, len(env))
	for i, variable := range slices.Sorted(maps.Keys(env)) {
		texts = append(texts, struct {
			into *string
			text string
		}{&s.env[i], variable + "=" + fmt.Sprint(env[variable])})
	}
	for _, t := range texts {
		var err error
		if *t.into, err = fill(t.text, values); err != nil {
			return nil, err
		}
	}
	return s, nil
}

var (
	expression = regexp.MustCompile(`\$\{\{ *(.*?) *\}\}`)
	// comparison matches the conditions the lanes' steps have, joined by &&.
	comparison = regexp.MustCompile(`^(?:([\w.]+) (==|!=) '([^']*)'|(!?)startsWith\(([\w.]+), '([^']*)'\))$`)
)

// fill puts the values in the place of the expressions that name them.
func fill(text string, values map[string]string) (string, error) {
	var unknown error
	filled := expression.ReplaceAllStringFunc(text, func(found string) string {
		name := expression.FindStringSubmatch(found)[1]
		value, ok := values[name]
		if !ok {
			unknown = fmt.Errorf("the tracer cannot work out %s", found)
		}
		return value
	})
	return filled, unknown
}

// evaluate reports whether a step's condition holds.
func evaluate(condition string, values map[string]string) (bool, error) {
	if whole, ok := strings.CutPrefix(condition, "${{"); ok {
		condition = strings.TrimSpace(strings.TrimSuffix(whole, "}}"))
	}
	for term := range strings.SplitSeq(condition, " && ") {
		m := comparison.FindStringSubmatch(term)
		if m == nil {
			return false, fmt.Errorf("the tracer cannot work out %q", condition)
		}
		value, ok := values[m[1]+m[5]]
		if !ok {
			return false, fmt.Errorf("the tracer cannot work out %q", condition)
		}
		holds := value == m[3]
		if m[5] != "" {
			holds = strings.HasPrefix(value, m[6])
		}
		if holds == (m[2] == "!=" || m[4] == "!") {
			return false, nil
		}
	}
	return true, nil
}

// stepRun is what one step did.
type stepRun struct {
	seen *filetrace.Trace
	// output is what it printed, and rows and report are the files its tests'
	// results went to, if it has any.
	output, rows, report string
}

// run runs the step the way GitHub does, with bash and from the root, and fails
// when the step does. The step's tests say which of them they skipped.
func (t *tracer) run(s traceStep) (stepRun, error) {
	files, err := os.MkdirTemp(t.scratch, "step-")
	if err != nil {
		return stepRun{}, err
	}
	script := filepath.Join(files, "script.sh")
	if err := os.WriteFile(script, []byte(s.script), 0o600); err != nil {
		return stepRun{}, err
	}
	ran := stepRun{output: filepath.Join(files, "output"), rows: filepath.Join(files, "rows.tsv"), report: filepath.Join(files, "vitest.json")}
	printed, err := os.Create(ran.output)
	if err != nil {
		return stepRun{}, err
	}
	defer func() { _ = printed.Close() }()
	cmd := exec.CommandContext(context.Background(), "bash", "-e", script)
	cmd.Dir, cmd.Stdout, cmd.Stderr = filepath.Join(t.root, s.dir), printed, printed
	cmd.Env = slices.Concat(os.Environ(), s.env, []string{"EVENER_GATE_TIMING_TSV=" + ran.rows, "TEST_VERBOSE=-v"})
	// A step that runs vitest names a file for its report. The tests of
	// evener-dev look at the variable, so no other step gets it.
	const report = "EVENER_WEB_VITEST_JSON="
	if slices.ContainsFunc(s.env, func(entry string) bool { return strings.HasPrefix(entry, report) }) {
		cmd.Env = append(cmd.Env, report+ran.report)
	}
	if s.untraced {
		err = cmd.Run()
	} else if ran.seen, err = filetrace.Run(cmd); err == nil {
		switch {
		case ran.seen.Failed != "":
			err = fmt.Errorf("the step %s under the tracer", ran.seen.Failed)
		case len(ran.seen.Unplaced) > 0:
			err = fmt.Errorf("the tracer cannot tell which folder these are in: %s", strings.Join(ran.seen.Unplaced, ", "))
		}
	}
	if err != nil {
		data, _ := os.ReadFile(ran.output)
		_, _ = t.report.Write(data)
	}
	return ran, err
}
