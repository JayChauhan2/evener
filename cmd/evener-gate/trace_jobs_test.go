package gate

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"primeradiant.com/evener/cmd/evener-cilanes/reach/reachtest"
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
			got = append(got, l.ID())
		}
		if !slices.Equal(got, want) || (err == nil) != (want != nil) {
			t.Errorf("%q names %q, %v", text, got, err)
		}
		if short := strings.Join(strings.Fields(text), " "); err == nil && namesOf(lanes) != short {
			t.Errorf("%q is written %q", text, namesOf(lanes))
		}
	}
}

// A lane that no job names could rest on a rule that misses a file for as long as
// it exists. GitHub shortens a job's name of more than 100 characters, and the
// name is what says which lanes the job traced.
func TestTheTraceJobsNameEveryLaneOnce(t *testing.T) {
	var named []string
	for _, job := range traceJobs {
		if name := "trace / " + job.Lanes; len(name) > 100 {
			t.Errorf("%q has %d characters", name, len(name))
		}
		lanes, err := lanesNamed(job.Lanes)
		if err != nil {
			t.Error(err)
		}
		for _, l := range lanes {
			named = append(named, l.ID())
		}
	}
	slices.Sort(named)
	if want := slices.Sorted(slices.Values(tracedLanes())); !slices.Equal(named, want) {
		t.Errorf("traced %q\nwant   %q", named, want)
	}
}

// Every change runs a lane whose tests may read any file, so no rule can miss
// one for it and no job names it. Once the rules narrow, a job does.
func TestTheTraceJobsLeaveOutLanesThatEveryChangeRuns(t *testing.T) {
	everyChange := []string{"fuzz-parts/agent", "fuzz-parts/others", "race-root-parts/repo", "tests-parts/root-repo"}
	for name, tc := range map[string]struct {
		test    string
		leftOut []string
	}{
		"lists the repository": {`exec.Command("git", "ls-files", "-z")`, everyChange},
		"asks for a version":   {`exec.Command("git", "version")`, nil},
	} {
		files := reachtest.Files()
		files["audit_test.go"] = "package evener_test\n\nimport \"os/exec\"\n\nvar list = " + tc.test + "\n"
		var out, report bytes.Buffer
		if code := Run([]string{"trace-jobs", "--repo", reachtest.Commit(t, files)}, &out, &report); code != 0 {
			t.Fatalf("exit %d: %s", code, report.String())
		}
		var jobs []map[string]string
		if err := json.Unmarshal(bytes.TrimPrefix(out.Bytes(), []byte("jobs=")), &jobs); err != nil {
			t.Fatalf("%q: %v", out.String(), err)
		}
		var named []string
		for _, job := range jobs {
			lanes, err := lanesNamed(job["lanes"])
			if err != nil || job["go-cache-kind"] == "" {
				t.Errorf("%v: %v", job, err)
			}
			for _, l := range lanes {
				named = append(named, l.ID())
			}
		}
		for _, id := range tracedLanes() {
			if slices.Contains(named, id) == slices.Contains(tc.leftOut, id) {
				t.Errorf("a root test that %s: a job names %s: %v", name, id, slices.Contains(named, id))
			}
			if slices.Contains(tc.leftOut, id) != strings.Contains(report.String(), id) {
				t.Errorf("a root test that %s: the report on %s: %q", name, id, report.String())
			}
		}
	}
}

// The workflow runs the jobs that the command chose, under the names it gave
// them.
func TestTheTraceWorkflowRunsTheChosenJobs(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/input-trace.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Name     string            `yaml:"name"`
			Needs    string            `yaml:"needs"`
			Outputs  map[string]string `yaml:"outputs"`
			Strategy struct {
				Matrix map[string]string `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []map[string]any `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	trace, tracer := workflow.Jobs["trace"], workflow.Jobs["tracer"]
	if trace.Name != "trace / ${{ matrix.lanes }}" || trace.Needs != "tracer" || trace.Strategy.Matrix["include"] != "${{ fromJSON(needs.tracer.outputs.jobs) }}" {
		t.Errorf("the traces: %+v", trace)
	}
	chosen := slices.ContainsFunc(tracer.Steps, func(step map[string]any) bool {
		run, _ := step["run"].(string)
		return step["id"] == "jobs" && strings.Contains(run, `trace-jobs >> "$GITHUB_OUTPUT"`)
	})
	if tracer.Outputs["jobs"] != "${{ steps.jobs.outputs.jobs }}" || !chosen {
		t.Errorf("the choice: %+v", tracer)
	}
}
