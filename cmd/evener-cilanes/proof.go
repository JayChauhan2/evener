package cilanes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"time"
)

// proofFormat is the version of proofDocument. A reader refuses any other.
const proofFormat = 1

// proofDocument is what one CI run proved about one tree, from the state
// GitHub gave its jobs when it was written. A run still going has jobs yet to
// prove anything, and they are listed as running.
type proofDocument struct {
	Format int `json:"format"`
	// Engine is the engineVersion that worked out the keys.
	Engine string   `json:"engine"`
	Run    proofRun `json:"run"`
	// Tree is the git tree the run checked out.
	Tree   string  `json:"tree"`
	Proofs []proof `json:"proofs"`
}

// proofRun identifies a workflow run, as GitHub's API describes it.
type proofRun struct {
	ID             int64  `json:"id"`
	Attempt        int    `json:"attempt"`
	Workflow       string `json:"workflow"`
	Event          string `json:"event"`
	Repository     string `json:"repository"`
	HeadRepository string `json:"head_repository"`
	HeadBranch     string `json:"head_branch"`
	HeadSHA        string `json:"head_sha"`
}

// A proof is one outcome of one check, and the job that decided it. A check
// has a proof for every job of it that failed, and one more if the rest is
// good: all its jobs passed, or some are still running and the others passed.
type proof struct {
	Check     string    `json:"check"`
	Key       string    `json:"key"`
	Outcome   outcome   `json:"outcome"`
	Attempt   int       `json:"attempt"`
	Job       int64     `json:"job"`
	StartedAt time.Time `json:"started_at"`
	// CompletedAt is zero for a running job.
	CompletedAt time.Time `json:"completed_at"`
}

type outcome string

const (
	passed  outcome = "pass"
	failed  outcome = "fail"
	running outcome = "running"
)

// apiRun is the part of GitHub's workflow run object the engine reads.
type apiRun struct {
	ID             int64         `json:"id"`
	RunAttempt     int           `json:"run_attempt"`
	Status         string        `json:"status"`
	Path           string        `json:"path"`
	Event          string        `json:"event"`
	HeadBranch     string        `json:"head_branch"`
	HeadSHA        string        `json:"head_sha"`
	Repository     apiRepository `json:"repository"`
	HeadRepository apiRepository `json:"head_repository"`
}

type apiRepository struct {
	FullName string `json:"full_name"`
}

func (r apiRun) proofRun() proofRun {
	return proofRun{
		ID: r.ID, Attempt: r.RunAttempt, Workflow: r.Path, Event: r.Event,
		Repository: r.Repository.FullName, HeadRepository: r.HeadRepository.FullName,
		HeadBranch: r.HeadBranch, HeadSHA: r.HeadSHA,
	}
}

// apiRuns is a workflow run object, or one page of GitHub's list of them.
type apiRuns struct {
	apiRun
	WorkflowRuns []apiRun `json:"workflow_runs"`
}

// readRuns reads GitHub's record of workflow runs, by run id.
func readRuns(file string) (map[int64]apiRun, error) {
	pages, err := readJSONValues[apiRuns](file)
	if err != nil {
		return nil, err
	}
	runs := map[int64]apiRun{}
	for _, page := range pages {
		for _, run := range append(page.WorkflowRuns, page.apiRun) {
			// A run listed twice was re-run in between.
			if run.ID != 0 && run.RunAttempt > runs[run.ID].RunAttempt {
				runs[run.ID] = run
			}
		}
	}
	return runs, nil
}

// apiJobs is one page of GitHub's list of a run's jobs.
type apiJobs struct {
	TotalCount int      `json:"total_count"`
	Jobs       []apiJob `json:"jobs"`
}

type apiJob struct {
	ID          int64     `json:"id"`
	RunID       int64     `json:"run_id"`
	RunAttempt  int       `json:"run_attempt"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// readJSONValues decodes every JSON value in a file: gh api --paginate
// writes one per page.
func readJSONValues[T any](file string) ([]T, error) {
	in, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	var values []T
	for decoder := json.NewDecoder(in); ; {
		var value T
		switch err := decoder.Decode(&value); {
		case errors.Is(err, io.EOF):
			return values, nil
		case err != nil:
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		values = append(values, value)
	}
}

// recordProofs turns a run's jobs into proofs about the tree a analyzes. It
// fails unless the pages hold every job of every attempt: a missing one could
// be the failure a later attempt hid.
func recordProofs(a *analysis, run proofRun, pages []apiJobs) (proofDocument, error) {
	doc := proofDocument{Format: proofFormat, Engine: engineVersion(), Run: run, Tree: a.tree.id, Proofs: []proof{}}
	names, err := a.laneNames()
	if err != nil {
		return doc, err
	}
	keys, err := a.keys()
	if err != nil {
		return doc, err
	}
	prove := func(check string, outcome outcome, job apiJob) {
		doc.Proofs = append(doc.Proofs, proof{
			Check: check, Key: keys[check], Outcome: outcome, Attempt: job.RunAttempt, Job: job.ID,
			StartedAt: job.StartedAt, CompletedAt: job.CompletedAt,
		})
	}
	total, seen, attempts, latest := 0, map[int64]bool{}, map[int]bool{}, map[string]apiJob{}
	for _, page := range pages {
		total = max(total, page.TotalCount)
		for _, job := range page.Jobs {
			if job.RunID != run.ID {
				return doc, fmt.Errorf("job %d belongs to run %d, not run %d", job.ID, job.RunID, run.ID)
			}
			if seen[job.ID] {
				continue
			}
			seen[job.ID], attempts[job.RunAttempt] = true, true
			check, outcome := names[job.Name], outcomeOf(job)
			switch {
			case check == "" || outcome == "":
			case outcome == failed:
				prove(check, failed, job)
			case job.RunAttempt >= latest[job.Name].RunAttempt:
				latest[job.Name] = job
			}
		}
	}
	if len(seen) == 0 || len(seen) < total {
		return doc, fmt.Errorf("run %d has %d jobs, and the list holds %d", run.ID, total, len(seen))
	}
	for attempt := 1; attempt <= run.Attempt; attempt++ {
		if !attempts[attempt] {
			return doc, fmt.Errorf("run %d is on attempt %d, and the job list holds nothing of attempt %d", run.ID, run.Attempt, attempt)
		}
	}
	for _, l := range catalog {
		// The oldest of its jobs is how old the lane's pass is, and one still
		// running keeps the lane from having passed.
		var decisive *apiJob
		complete := true
		for _, name := range slices.Sorted(maps.Keys(names)) {
			if names[name] != l.id() {
				continue
			}
			job, ok := latest[name]
			complete = complete && ok
			if decisive == nil || outcomeOf(*decisive) == passed && (outcomeOf(job) == running || job.CompletedAt.Before(decisive.CompletedAt)) {
				decisive = &job
			}
		}
		if complete && decisive != nil {
			prove(l.id(), outcomeOf(*decisive), *decisive)
		}
	}
	return doc, doc.validate()
}

// outcomeOf reports what a job proves, or "" when it proves nothing: a skipped
// job did not run. Any other end but success is a failure, a cancelled job
// included: a job stopped at its time limit can end cancelled.
func outcomeOf(job apiJob) outcome {
	switch {
	case job.Status != "completed":
		return running
	case job.Conclusion == "skipped":
		return ""
	case job.Conclusion == "success":
		return passed
	default:
		return failed
	}
}

var (
	objectID  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	keyDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// validate reports the first thing in the document that no run would write.
func (d proofDocument) validate() error {
	switch {
	case d.Format != proofFormat:
		return fmt.Errorf("format %d, and this engine reads only format %d", d.Format, proofFormat)
	case !keyDigest.MatchString(d.Engine):
		return fmt.Errorf("engine %q is not a digest", d.Engine)
	case !objectID.MatchString(d.Tree):
		return fmt.Errorf("tree %q is not a git object id", d.Tree)
	case d.Run.ID <= 0 || d.Run.Attempt <= 0:
		return fmt.Errorf("run %d attempt %d does not identify a run", d.Run.ID, d.Run.Attempt)
	}
	keys, jobs := map[string]string{}, map[int64]bool{}
	for _, p := range d.Proofs {
		switch key, ok := keys[p.Check]; {
		case p.Check == "" || !keyDigest.MatchString(p.Key):
			return fmt.Errorf("check %q has key %q", p.Check, p.Key)
		case ok && key != p.Key:
			return fmt.Errorf("check %s has two keys for one tree", p.Check)
		case p.Outcome != passed && p.Outcome != failed && p.Outcome != running:
			return fmt.Errorf("check %s has outcome %q", p.Check, p.Outcome)
		case p.Attempt <= 0 || p.Attempt > d.Run.Attempt:
			return fmt.Errorf("check %s ran in attempt %d of %d", p.Check, p.Attempt, d.Run.Attempt)
		case p.Job <= 0 || jobs[p.Job]:
			return fmt.Errorf("check %s repeats job %d", p.Check, p.Job)
		case p.StartedAt.IsZero() || (p.Outcome == running) != p.CompletedAt.IsZero() || p.Outcome != running && p.CompletedAt.Before(p.StartedAt):
			return fmt.Errorf("check %s ran from %s to %s", p.Check, p.StartedAt, p.CompletedAt)
		}
		keys[p.Check], jobs[p.Job] = p.Key, true
	}
	return nil
}

// readProofDocument reads one document strictly: a field this engine does
// not know may change what the others mean.
func readProofDocument(file string) (proofDocument, error) {
	var doc proofDocument
	in, err := os.Open(file)
	if err != nil {
		return doc, err
	}
	defer func() { _ = in.Close() }()
	decoder := json.NewDecoder(in)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return doc, fmt.Errorf("%s: %w", file, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return doc, fmt.Errorf("%s: more than one JSON value", file)
	}
	if err := doc.validate(); err != nil {
		return doc, fmt.Errorf("%s: %w", file, err)
	}
	return doc, nil
}

// provingWorkflows are the workflows whose runs may prove a check.
var provingWorkflows = []string{workflowFile}

// runUnknown refuses a document whose run GitHub does not list.
const runUnknown = "run-unknown"

// refusal says why nothing in the document may be relied on, or "" when it
// may. known holds GitHub's own record of each run, by run id, so a document
// cannot vouch for where it came from.
func (d proofDocument) refusal(repository string, known map[int64]apiRun) string {
	listed, ok := known[d.Run.ID]
	run, latest := listed.proofRun(), listed.RunAttempt
	run.Attempt = d.Run.Attempt
	switch {
	case !ok:
		return runUnknown
	case run != d.Run || d.Run.Attempt > latest:
		return "run-differs"
	case run.Repository != repository || run.HeadRepository != repository:
		return "foreign-repository"
	case !slices.Contains(provingWorkflows, run.Workflow):
		return "workflow-proves-nothing"
	}
	return ""
}
