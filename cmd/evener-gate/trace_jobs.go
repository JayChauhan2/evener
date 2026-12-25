package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// traceJob is one job of input-trace.yml, which traces its lanes one after the
// other and starts from the Go cache of that kind.
type traceJob struct {
	Lanes       string `json:"lanes"`
	GoCacheKind string `json:"go-cache-kind"` //nolint:tagliatelle // the workflow names it as the action's input
}

// traceJobs name every lane whose results may be reused. Lanes share a job where
// they build the same things.
var traceJobs = []traceJob{
	{"web-unit", "web-unit"},
	{"web-browser", "web-browser"},
	{"native api-package", "web-unit"},
	{"static-build", "static-build"},
	{"lint-golangci", "lint-golangci"},
	{"lint-tagged", "lint-tagged"},
	{"fuzz-checks", "fuzz-checks"},
	{"race-root-parts/{hub-1,hub-2,hub-3,hub-4}", "race-root-hub"},
	{"race-root-parts/{cli,repo,index,internal,rest}", "race-root-rest"},
	{"race-module-shards/{agent-1,agent-2,agent-3,agent-subpackages}", "race-agent"},
	{"race-module-shards/nonagent", "race-nonagent"},
	{"tests-parts/{root-hub-1,root-hub-2,root-cli,root-repo,root-index,root-internal,root-rest}", "tests-root"},
	{"tests-parts/{agent-1,agent-2,nonroot-rest}", "tests-nonroot"},
	{"hub-integration", "tests-root"},
	{"fuzz-parts/{agent,others}", "fuzz"},
}

// traceJobsCommand prints the jobs that trace HEAD, as an output of a step, and
// says which lanes they leave out. Those are the lanes that every change runs:
// no rule can miss a file for them. A job's name says which lanes it traced, so
// one left out has no trace, and needs one as soon as the rules narrow.
func traceJobsCommand(repo string, stdout, report io.Writer) error {
	a, err := analyze(repo, "HEAD")
	if err != nil {
		return err
	}
	everyChange := a.ws.LanesReadingEverything()
	var jobs []traceJob
	for _, job := range traceJobs {
		lanes, err := lanesNamed(job.Lanes)
		if err != nil {
			return err
		}
		lanes = slices.DeleteFunc(lanes, func(l reach.Lane) bool {
			leaveOut := everyChange[slices.IndexFunc(catalog, func(c reach.Lane) bool { return c.ID() == l.ID() })]
			if leaveOut {
				_, _ = fmt.Fprintf(report, "%s: not traced: every change runs it, since its tests may read any file of the repository\n", l.ID())
			}
			return leaveOut
		})
		if len(lanes) > 0 {
			jobs = append(jobs, traceJob{namesOf(lanes), job.GoCacheKind})
		}
	}
	data, err := json.Marshal(jobs)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "jobs=%s\n", data)
	return err
}

// lanesNamed are the lanes whose ids the text gives, in the short form that
// names a trace job: job/{a,b} is job/a and job/b.
func lanesNamed(text string) ([]reach.Lane, error) {
	var ids []string
	for word := range strings.FieldsSeq(text) {
		job, cells, short := strings.Cut(word, "/{")
		cells, closed := strings.CutSuffix(cells, "}")
		if short != closed {
			return nil, fmt.Errorf("%q names no lanes", word)
		}
		if !short {
			ids = append(ids, word)
			continue
		}
		for cell := range strings.SplitSeq(cells, ",") {
			ids = append(ids, job+"/"+cell)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("name the lanes to trace")
	}
	var lanes []reach.Lane
	for _, id := range ids {
		i := slices.IndexFunc(catalog, func(l reach.Lane) bool { return l.ID() == id })
		if i < 0 {
			return nil, fmt.Errorf("no lane is called %q", id)
		}
		lanes = append(lanes, catalog[i])
	}
	return lanes, nil
}

// namesOf is the short form of the lanes' ids, which lanesNamed reads.
func namesOf(lanes []reach.Lane) string {
	var names []string
	for i := 0; i < len(lanes); {
		var cells []string
		job := lanes[i].Job
		for ; i < len(lanes) && lanes[i].Job == job; i++ {
			cells = append(cells, lanes[i].Cell)
		}
		switch {
		case len(cells) > 1:
			job += "/{" + strings.Join(cells, ",") + "}"
		case cells[0] != "":
			job += "/" + cells[0]
		}
		names = append(names, job)
	}
	return strings.Join(names, " ")
}
