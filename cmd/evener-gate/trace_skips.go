package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// skips are the tests that skipped: Go's by package, and how many of the
// others, whose runners print no names.
type skips struct {
	tests  map[string][]string
	others int
}

var (
	colour = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// skippedTest and testedPackage are lines that go test -v prints. A
	// package's own line follows those of its tests.
	skippedTest   = regexp.MustCompile(`^\s*--- SKIP: (\S+) \(`)
	testedPackage = regexp.MustCompile(`^(?:ok  |FAIL)\t(\S+)\t`)
	// skippedOthers are the lines on which vitest, Playwright and Node's own
	// runner say how many skipped.
	skippedOthers = regexp.MustCompile(`^\s*(?:Tests\s.*?\b(\d+) skipped\b.*|(\d+) skipped|[#ℹ] skipped (\d+))$`)
)

// readSkips reads what a step's tests say in its output, and in the files that
// run-module-tests.sh and web-checks write for the timing budget, since those
// print no more than whether a package passed.
func readSkips(ran stepRun) (skips, error) {
	found := skips{tests: map[string][]string{}}
	output, err := os.ReadFile(ran.output)
	if err != nil {
		return found, err
	}
	var waiting []string
	for line := range strings.Lines(colour.ReplaceAllString(string(output), "")) {
		line = strings.TrimRight(line, "\r\n")
		if m := skippedTest.FindStringSubmatch(line); m != nil {
			waiting = append(waiting, m[1])
		} else if m := testedPackage.FindStringSubmatch(line); m != nil {
			found.tests[m[1]] = append(found.tests[m[1]], waiting...)
			waiting = nil
		} else if m := skippedOthers.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1] + m[2] + m[3])
			if err != nil {
				return found, err
			}
			found.others += n
		}
	}
	rows, err := os.ReadFile(ran.rows)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return found, err
	}
	for line := range strings.Lines(string(rows)) {
		if fields := strings.Split(strings.TrimSpace(line), "\t"); fields[0] == "SKIP" && len(fields) == 3 {
			found.tests[fields[1]] = append(found.tests[fields[1]], fields[2])
		}
	}
	data, err := os.ReadFile(ran.report)
	if errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	var report struct {
		Skipped int `json:"numPendingTests"` //nolint:tagliatelle // vitest's reporter spells the key in camelCase
	}
	if err == nil {
		err = json.Unmarshal(data, &report)
	}
	found.others += report.Skipped
	return found, err
}

// skippedOnlyHere names the tests of a step that skipped because the tracer was
// there. Go tests that skipped run again without it, and a step with other
// tests that did runs again as a whole. A step that passed has begun every test
// it was to run, so a skip is how one can go unseen.
func (t *tracer) skippedOnlyHere(l reach.Lane, s traceStep, ran stepRun) ([]string, error) {
	traced, err := readSkips(ran)
	if err != nil {
		return nil, err
	}
	var found []string
	if traced.others > 0 {
		s.untraced = true
		again, err := t.run(s)
		if err != nil {
			return nil, err
		}
		plain, err := readSkips(again)
		if err != nil {
			return nil, err
		}
		if fewer := traced.others - plain.others; fewer > 0 {
			found = append(found, fmt.Sprintf("%d of the tests of %q", fewer, s.name))
		}
	}
	count := 0
	for _, pkg := range slices.Sorted(maps.Keys(traced.tests)) {
		tests := traced.tests[pkg]
		if len(tests) == 0 {
			continue
		}
		count += len(tests)
		still, err := t.skipUntraced(l, s, ran, pkg, tests)
		if err != nil {
			return nil, err
		}
		for _, test := range tests {
			if !slices.Contains(still, test) {
				found = append(found, pkg+"."+test)
			}
		}
	}
	if count += traced.others; count > 0 {
		_, err = fmt.Fprintf(t.report, "%s: %s: %d tests skipped, and ran again without the tracer\n", l.ID(), s.name, count)
	}
	return found, err
}

// skipUntraced runs tests of a package as the lane does, without the tracer, and
// returns those that skip. Whether they pass is not asked.
func (t *tracer) skipUntraced(l reach.Lane, s traceStep, ran stepRun, pkg string, tests []string) (still []string, err error) {
	var top []string
	for _, test := range tests {
		name, _, _ := strings.Cut(test, "/")
		top = append(top, regexp.QuoteMeta(name))
	}
	slices.Sort(top)
	args := []string{"test", "-count=1", "-v", "-run", "^(" + strings.Join(slices.Compact(top), "|") + ")$"}
	if strings.HasPrefix(l.Job, "race-") {
		args = append(args, "-race")
	}
	if l.Job == "fuzz-parts" {
		args = append(args, "-tags", "evenerfuzz")
	}
	dir, err := output(t.root, "go", "list", "-f", "{{.Dir}}", pkg)
	if err != nil {
		return nil, err
	}
	tested := ran.seen.Tests[strings.TrimSpace(string(dir))]
	if len(tested) == 0 {
		return nil, fmt.Errorf("the trace does not show the tests of %s", pkg)
	}
	if slices.ContainsFunc(tested, func(arg string) bool { return arg == "-test.short" || arg == "-test.short=true" }) {
		args = append(args, "-short")
	}
	// The scripts give the tests a folder for temporary files, whose place some
	// tests look at. It is gone, and so is the binary that lay in it.
	place := filepath.Dir(tested[0])
	for _, err := os.Stat(place); err != nil; _, err = os.Stat(place) {
		place = filepath.Dir(place)
	}
	temporary, err := os.MkdirTemp(place, "evener-gate-trace-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(temporary)) }()
	cmd := exec.CommandContext(context.Background(), "go", append(args, pkg)...)
	cmd.Dir, cmd.Env = t.root, slices.Concat(os.Environ(), s.env, []string{"TMPDIR=" + temporary})
	printed, err := cmd.Output()
	if _, ended := errors.AsType[*exec.ExitError](err); err != nil && !ended {
		return nil, err
	}
	for line := range strings.Lines(string(printed)) {
		if m := skippedTest.FindStringSubmatch(line); m != nil {
			still = append(still, m[1])
		}
	}
	return still, nil
}
