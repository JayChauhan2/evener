package gate

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const traceWorkflowFile = "../../.github/workflows/input-trace.yml"

// tracedLanes are the lanes of whose results the gate reuses some and that do
// not run for every change.
func tracedLanes() []string {
	var ids []string
	for _, l := range catalog {
		if l.provedBy == anyRun && !l.wholeTree {
			ids = append(ids, l.id())
		}
	}
	return ids
}

// A lane that no job traces could rest on a rule that misses a file for as long
// as it exists. GitHub shortens a job's name of more than 100 characters, and
// the name is what says which lanes the job covers.
func TestTheTraceWorkflowCoversEveryLaneOnce(t *testing.T) {
	data, err := os.ReadFile(traceWorkflowFile)
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs struct {
			Trace struct {
				Name     string `yaml:"name"`
				Strategy struct {
					Matrix struct {
						Include []struct {
							Lanes string `yaml:"lanes"`
						} `yaml:"include"`
					} `yaml:"matrix"`
				} `yaml:"strategy"`
			} `yaml:"trace"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var covered []string
	for _, cell := range workflow.Jobs.Trace.Strategy.Matrix.Include {
		name := strings.ReplaceAll(workflow.Jobs.Trace.Name, "${{ matrix.lanes }}", cell.Lanes)
		if len(name) > 100 {
			t.Errorf("%q has %d characters", name, len(name))
		}
		named, ok := strings.CutPrefix(name, "trace / ")
		lanes, err := lanesNamed(named)
		if !ok || err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		for _, l := range lanes {
			covered = append(covered, l.id())
		}
	}
	slices.Sort(covered)
	if want := slices.Sorted(slices.Values(tracedLanes())); !slices.Equal(covered, want) {
		t.Errorf("traced %q\nwant   %q", covered, want)
	}
}

// Every step of a traced lane is one the tracer runs or one it has a reason to
// leave out, in the workflow as it stands.
func TestTheTracerReadsTheStepsOfEveryLane(t *testing.T) {
	_, jobs := readRealWorkflow(t)
	tr := &tracer{analysis: &analysis{jobs: jobs}, goCache: "/cache"}
	for _, id := range tracedLanes() {
		lanes, err := lanesNamed(id)
		if err != nil {
			t.Fatal(err)
		}
		steps, err := tr.stepsOf(lanes[0])
		if err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		if !slices.ContainsFunc(steps, func(s traceStep) bool { return !s.untraced && s.script != "" }) {
			t.Errorf("%s has nothing to trace in %+v", id, steps)
		}
		realSandbox := slices.ContainsFunc(steps, func(s traceStep) bool {
			return !s.untraced && slices.Contains(s.env, "EVENER_TEST_BWRAP_PROBE_REQUIRED=1")
		})
		if want := id == "tests-parts/root-repo"; realSandbox != want {
			t.Errorf("%s runs the tests of a real sandbox: %v", id, realSandbox)
		}
	}
}

func TestStepsRunAsTheWorkflowSays(t *testing.T) {
	const job = `
strategy:
  matrix:
    part: [one, two]
    exclude: ${{ fromJSON(needs.changes.outputs.exclude) }}
steps:
  - uses: actions/checkout@v7
  - name: Run ${{ matrix.part }}
    working-directory: sub/${{ matrix.part }}
    env:
      B: -${{ matrix.part }}
      A: 1
    run: make ${{ matrix.part }}
  - if: matrix.part == 'two' && github.event_name != 'push'
    run: only two
  - if: ${{ github.event_name == 'push' }}
    run: never
  - if: "!startsWith(matrix.part, 'tw')"
    run: only one
  - name: Install Playwright Chromium
    run: install
  - name: Install golangci-lint
    shell: bash
    run: install
`
	tr := &tracer{analysis: &analysis{jobs: map[string]map[string]any{"j": readJob(t, job)}}}
	for cell, want := range map[string][]traceStep{
		"one": {
			{name: "Run one", script: "make one", dir: "sub/one", env: []string{"A=1", "B=-one"}},
			{script: "only one"},
			{name: "Install Playwright Chromium", script: "install", untraced: true},
		},
		"two": {
			{name: "Run two", script: "make two", dir: "sub/two", env: []string{"A=1", "B=-two"}},
			{script: "only two"},
			{name: "Install Playwright Chromium", script: "install", untraced: true},
		},
	} {
		got, err := tr.stepsOf(lane{job: "j", cell: cell})
		if err != nil || !slices.EqualFunc(got, want, func(a, b traceStep) bool {
			return a.name == b.name && a.script == b.script && a.dir == b.dir && slices.Equal(a.env, b.env) && a.untraced == b.untraced
		}) {
			t.Errorf("%s: %+v, %v\nwant %+v", cell, got, err, want)
		}
	}
}

func readJob(t *testing.T, text string) map[string]any {
	t.Helper()
	var job map[string]any
	if err := yaml.Unmarshal([]byte(text), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

// What the tracer cannot run as GitHub would is an error. Leaving it out would
// let the lane count as covered.
func TestAStepTheTracerCannotRunIsAnError(t *testing.T) {
	for name, job := range map[string]string{
		"no steps":         "runs-on: ubuntu-24.04",
		"nothing left":     "steps: [{uses: actions/checkout@v7}]",
		"another action":   "steps: [{uses: someone/lint@v1}, {run: make}]",
		"another key":      "steps: [{run: make, shell: python}]",
		"another function": "steps: [{run: make, if: \"always()\"}]",
		"either":           "steps: [{run: make, if: \"github.event_name == 'push' || github.event_name == 'schedule'\"}]",
		"no such value":    "steps: [{run: make, if: \"matrix.part == 'one'\"}]",
		"in a script":      "steps: [{run: \"make ${{ secrets.TOKEN }}\"}]",
		"in a variable":    "steps: [{run: make, env: {A: \"${{ steps.a.outputs.b }}\"}}]",
		"job variables":    "{env: {A: b}, steps: [{run: make}]}",
		"job defaults":     "{defaults: {run: {working-directory: sub}}, steps: [{run: make}]}",
		"job container":    "{container: ubuntu, steps: [{run: make}]}",
	} {
		tr := &tracer{analysis: &analysis{jobs: map[string]map[string]any{"j": maps.Clone(readJob(t, job))}}}
		if steps, err := tr.stepsOf(lane{job: "j"}); err == nil {
			t.Errorf("%s: %+v", name, steps)
		}
	}
}
