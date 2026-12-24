package cilanes

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

const ownRepository = "owner/repo"

// gate is a repository whose runs prove things, with the files a workflow
// would hand the engine: the API's view of its runs, and their documents.
type gate struct {
	t      *testing.T
	repo   string
	proofs string
	now    time.Time
	runs   []apiRun
}

func newGate(t *testing.T) *gate {
	t.Helper()
	return gateFor(t, commitFixture(t))
}

// gateFor is a gate on an existing repository, with nothing proved yet.
func gateFor(t *testing.T, repo string) *gate {
	t.Helper()
	return &gate{t: t, repo: repo, proofs: t.TempDir(), now: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
}

// commit changes files in the repository and returns the new commit. A nil
// content removes the file.
func (g *gate) commit(edits map[string]*string) string {
	g.t.Helper()
	for name, content := range edits {
		full := filepath.Join(g.repo, filepath.FromSlash(name))
		if content == nil {
			if err := os.Remove(full); err != nil {
				g.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(*content), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	gittest.Run(g.t, g.repo, "add", "-A")
	gittest.Run(g.t, g.repo, "commit", "-q", "-m", "change")
	return strings.TrimSpace(gittest.Run(g.t, g.repo, "rev-parse", "HEAD"))
}

func (g *gate) writeJSON(value any) string {
	g.t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		g.t.Fatal(err)
	}
	return g.writeFile(string(data))
}

func (g *gate) writeFile(content string) string {
	g.t.Helper()
	file, err := os.CreateTemp(g.t.TempDir(), "")
	if err != nil {
		g.t.Fatal(err)
	}
	if _, err := file.WriteString(content); err != nil {
		g.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		g.t.Fatal(err)
	}
	return file.Name()
}

// newRun is a run of this repository's CI that nothing is wrong with.
func (g *gate) newRun(attempt int) apiRun {
	run := apiRun{
		ID: int64(len(g.runs) + 1), RunAttempt: attempt, Status: "completed", Path: workflowFile, Event: "merge_group", HeadBranch: "queue",
		HeadSHA:    strings.Repeat("a", 40),
		Repository: apiRepository{ownRepository}, HeadRepository: apiRepository{ownRepository},
	}
	g.runs = append(g.runs, run)
	return run
}

// jobs are a run's jobs for every lane, all successful in its last attempt an
// hour ago. Each failure is a lane that failed in attempt 1 first.
func (g *gate) jobs(run apiRun, failures ...string) apiJobs {
	defined, err := readWorkflowJobs(memoryTree(fixtureFiles()))
	if err != nil {
		g.t.Fatal(err)
	}
	names, err := (&analysis{jobs: defined}).laneNames()
	if err != nil {
		g.t.Fatal(err)
	}
	var list apiJobs
	add := func(name, conclusion string, attempt int) {
		done := g.now.Add(-time.Hour)
		list.Jobs = append(list.Jobs, apiJob{
			ID: run.ID*1000 + int64(len(list.Jobs)), RunID: run.ID, RunAttempt: attempt, Name: name,
			Status: "completed", Conclusion: conclusion, StartedAt: done.Add(-time.Minute), CompletedAt: done,
		})
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if slices.Contains(failures, names[name]) {
			add(name, "failure", 1)
		}
		add(name, "success", run.RunAttempt)
	}
	list.TotalCount = len(list.Jobs)
	return list
}

// record runs the record command and returns its document, or "" when it
// fails.
func (g *gate) record(rev string, run apiRun, jobPages ...any) string {
	g.t.Helper()
	var pages strings.Builder
	for _, page := range jobPages {
		data, err := json.Marshal(page)
		if err != nil {
			g.t.Fatal(err)
		}
		pages.Write(data)
	}
	var stdout, stderr strings.Builder
	code := Run([]string{"record", "--repo", g.repo, "--tree", rev, "--run", g.writeJSON(run), "--jobs", g.writeFile(pages.String())}, &stdout, &stderr)
	if (code == 0) != (stdout.Len() > 0) {
		g.t.Fatalf("exit %d with %d bytes of output, stderr:\n%s", code, stdout.Len(), stderr.String())
	}
	return stdout.String()
}

// prove records a run of rev and stores its document.
func (g *gate) prove(rev string, failures ...string) apiRun {
	g.t.Helper()
	attempt := 1
	if len(failures) > 0 {
		attempt = 2
	}
	run := g.newRun(attempt)
	g.proveWith(rev, run, g.jobs(run, failures...))
	return run
}

func (g *gate) proveWith(rev string, run apiRun, jobs apiJobs) {
	g.t.Helper()
	document := g.record(rev, run, jobs)
	if document == "" {
		g.t.Fatal("record wrote no document")
	}
	g.store(document)
}

func (g *gate) store(document string) {
	g.t.Helper()
	name := filepath.Join(g.proofs, strconv.Itoa(len(g.documents()))+".json")
	if err := os.WriteFile(name, []byte(document), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gate) documents() []os.DirEntry {
	g.t.Helper()
	entries, err := os.ReadDir(g.proofs)
	if err != nil {
		g.t.Fatal(err)
	}
	return entries
}

// verdict runs the verdict command on rev. ok is false when it fails, and
// then it must have written nothing for the workflow to act on.
func (g *gate) verdict(rev string) (v verdict, outputs map[string]string, ok bool) {
	g.t.Helper()
	report := filepath.Join(g.t.TempDir(), "verdict.json")
	var stdout, stderr strings.Builder
	code := Run([]string{
		"verdict", "--repo", g.repo, "--tree", rev, "--proofs", g.proofs, "--repository", ownRepository,
		"--runs", g.writeJSON(map[string]any{"workflow_runs": g.runs}), "--now", g.now.Format(time.RFC3339), "--json", report,
	}, &stdout, &stderr)
	if code != 0 {
		if stdout.Len() != 0 {
			g.t.Fatalf("wrote outputs on failure: %q", stdout.String())
		}
		return verdict{}, nil, false
	}
	data, err := os.ReadFile(report)
	if err != nil {
		g.t.Fatal(err)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		g.t.Fatal(err)
	}
	return v, parseOutputs(g.t, stdout.String()), true
}

// decided are the checks a verdict decided a given way.
func (v verdict) decided(d decision) []string {
	var ids []string
	for _, check := range v.Checks {
		if check.Decision == d {
			ids = append(ids, check.Check)
		}
	}
	return ids
}

func (g *gate) requireDecisions(rev string, want map[decision][]string) verdict {
	g.t.Helper()
	v, _, ok := g.verdict(rev)
	if !ok {
		g.t.Fatal("the verdict failed")
	}
	for _, d := range []decision{reused, waiting, mustRun, disputed} {
		if got := v.decided(d); !slices.Equal(got, want[d]) {
			g.t.Errorf("%s = %q\nwant %q", d, got, want[d])
		}
	}
	return v
}

func without(ids []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(drop, id) })
}

func TestATreeAlreadyProvedRunsNothing(t *testing.T) {
	g := newGate(t)
	run := g.prove("HEAD")

	v := g.requireDecisions("HEAD", map[decision][]string{reused: allLaneIDs()})
	for _, check := range v.Checks {
		if check.Proof == nil || check.Proof.Run != run.ID || check.Proof.AgeSeconds != 3600 {
			t.Errorf("%s cites %+v, want run %d an hour ago", check.Check, check.Proof, run.ID)
		}
	}
	_, outputs, _ := g.verdict("HEAD")
	var skip []string
	if err := json.Unmarshal([]byte(outputs["skip"]), &skip); err != nil {
		t.Fatal(err)
	}
	for _, l := range catalog {
		if !slices.Contains(skip, l.job) {
			t.Errorf("%s is not skipped: %q", l.job, skip)
		}
	}
}

// The candidate's keys come from the proofs' engine or none, and a change
// runs the checks it reaches and names the file that did it.
func TestAChangeRunsTheChecksItReachesAndSaysWhy(t *testing.T) {
	g := newGate(t)
	far := g.prove("HEAD")
	g.commit(map[string]*string{"docs/developing-evener/testing.md": new("changed\n"), "README.md": new("new\n")})
	near := g.prove("HEAD")
	g.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})

	// No Go package names this file of the native app.
	runs := []string{"web-unit", "web-browser", "native", "api-package", "static-build", "lint-repository", "go-dependency-review"}
	v := g.requireDecisions("HEAD", map[decision][]string{mustRun: runs, reused: without(allLaneIDs(), runs...)})
	for _, check := range v.Checks {
		if check.Decision != mustRun {
			continue
		}
		if check.Cause == nil || check.Cause.File != "mobile-native/src/app.tsx" || check.Cause.Files != 1 || check.Cause.Run != near.ID {
			t.Errorf("%s runs because of %+v, want the one changed file since run %d, not %d", check.Check, check.Cause, near.ID, far.ID)
		}
	}
	_, outputs, _ := g.verdict("HEAD")
	if outputs["exclude_tests_parts"] != "[]" || strings.Contains(outputs["skip"], `"native"`) || !strings.Contains(outputs["skip"], `"tests-parts"`) {
		t.Errorf("outputs = %q", outputs)
	}
}

// A proof may be of a tree this repository never had or no longer has. It
// still counts, and what cannot be compared is left unexplained.
func TestAProofOfATreeTheRepositoryLacksStillCounts(t *testing.T) {
	g := newGate(t)
	g.prove("HEAD")
	name := filepath.Join(g.proofs, g.documents()[0].Name())
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var doc proofDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Tree = strings.Repeat("1", 40)
	if data, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
	g.requireDecisions("HEAD", map[decision][]string{reused: allLaneIDs()})
	g.commit(map[string]*string{"install.sh": new("changed\n")})
	v := g.requireDecisions("HEAD", map[decision][]string{mustRun: allLaneIDs()})
	if v.Checks[0].Cause != nil {
		t.Errorf("the cause is %+v", v.Checks[0].Cause)
	}
}

func TestADeletedOrRenamedFileRunsTheChecksItReached(t *testing.T) {
	const leaf = "agent/leaf/leaf.go"
	for name, edits := range map[string]map[string]*string{
		"deleted": {leaf: nil},
		"renamed": {leaf: nil, "agent/leaf/other.go": new(fixtureFiles()[leaf])},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGate(t)
			g.prove("HEAD")
			g.commit(edits)
			v, _, ok := g.verdict("HEAD")
			if !ok {
				t.Fatal("the verdict failed")
			}
			if got := v.decided(mustRun); !slices.Contains(got, "race-module-shards/agent-1") || !slices.Contains(got, "tests-parts/nonroot") {
				t.Errorf("only %q run", got)
			}
			if got := v.decided(reused); !slices.Contains(got, "native") {
				t.Errorf("only %q are reused", got)
			}
		})
	}
}

// A check that failed and then passed on one key is not proved by the pass:
// it runs, and it is reported apart from the checks that merely lack proof.
func TestAFailureIsNotHiddenByALaterPass(t *testing.T) {
	const flaky = "race-root-parts/hub"
	want := map[decision][]string{disputed: {flaky}, reused: without(allLaneIDs(), flaky)}

	t.Run("in a later attempt", func(t *testing.T) {
		g := newGate(t)
		g.prove("HEAD", flaky)
		g.requireDecisions("HEAD", want)
	})
	t.Run("in another run, long ago", func(t *testing.T) {
		g := newGate(t)
		run := g.newRun(1)
		jobs := g.jobs(run)
		for i, job := range jobs.Jobs {
			if job.Name == "race-root-parts / hub" {
				jobs.Jobs[i].Conclusion = "failure"
			}
			jobs.Jobs[i].StartedAt = job.StartedAt.AddDate(0, 0, -30)
			jobs.Jobs[i].CompletedAt = job.CompletedAt.AddDate(0, 0, -30)
		}
		g.proveWith("HEAD", run, jobs)
		g.prove("HEAD")
		g.requireDecisions("HEAD", want)

		// GitHub's list of runs has a page limit, and the old run drops off.
		g.runs = g.runs[1:]
		g.requireDecisions("HEAD", want)
	})
}

// A job that never ran to a success proves nothing; one that was skipped or
// has not finished is not evidence at all.
func TestOnlySuccessProves(t *testing.T) {
	repo := commitFixture(t)
	for conclusion, status := range map[string]string{
		"failure": "completed", "cancelled": "completed", "timed_out": "completed", "action_required": "completed",
		"skipped": "completed", "": "in_progress",
	} {
		t.Run(status+" "+conclusion, func(t *testing.T) {
			g := gateFor(t, repo)
			run := g.newRun(1)
			jobs := g.jobs(run)
			for i, job := range jobs.Jobs {
				if job.Name == "native" {
					jobs.Jobs[i].Conclusion, jobs.Jobs[i].Status = conclusion, status
					if status != "completed" {
						jobs.Jobs[i].CompletedAt = time.Time{}
					}
				}
			}
			g.proveWith("HEAD", run, jobs)
			g.requireDecisions("HEAD", map[decision][]string{mustRun: {"native"}, reused: without(allLaneIDs(), "native")})
		})
	}
}

// Nothing in a document vouches for the document: a run GitHub does not
// list, describes differently, or ran for a fork, proves nothing.
// stillRunning is a run of rev whose job for one lane has not ended, recorded
// at that moment.
func (g *gate) stillRunning(rev, lane string, attempt int) apiRun {
	g.t.Helper()
	run := g.newRun(attempt)
	run.Status = "in_progress"
	g.runs[len(g.runs)-1] = run
	jobs := g.jobs(run)
	for i := range jobs.Jobs {
		if attempt > 1 {
			// The first attempt passed whole.
			earlier := jobs.Jobs[i]
			earlier.ID, earlier.RunAttempt = earlier.ID+500, 1
			jobs.Jobs = append(jobs.Jobs, earlier)
		}
		if job := &jobs.Jobs[i]; job.Name == lane {
			job.Status, job.Conclusion, job.CompletedAt = "in_progress", "", time.Time{}
		}
	}
	jobs.TotalCount = len(jobs.Jobs)
	g.proveWith(rev, run, jobs)
	return run
}

// Two candidates that give a check one key need it run once: the second
// waits for the first's job.
func TestACheckAnotherRunIsProvingWaitsForIt(t *testing.T) {
	const lane = "native"
	others := without(allLaneIDs(), lane)
	wait := map[decision][]string{waiting: {lane}, reused: others}
	again := map[decision][]string{mustRun: {lane}, reused: others}
	repo := commitFixture(t)
	// ended is a run whose job for the lane ended this way.
	ended := func(g *gate, run apiRun, conclusion string) {
		jobs := g.jobs(run)
		jobs.Jobs[slices.IndexFunc(jobs.Jobs, func(job apiJob) bool { return job.Name == lane })].Conclusion = conclusion
		g.proveWith("HEAD", run, jobs)
	}

	t.Run("and says which", func(t *testing.T) {
		g := gateFor(t, repo)
		run := g.stillRunning("HEAD", lane, 1)
		v := g.requireDecisions("HEAD", wait)
		i := slices.IndexFunc(v.Checks, func(c checkVerdict) bool { return c.Check == lane })
		if got := v.Checks[i].Proof; got == nil || got.Run != run.ID || got.AgeSeconds != 3660 {
			t.Errorf("waits for %+v, want run %d, begun 61 minutes ago", got, run.ID)
		}
		// Until a workflow can wait, its outputs must not skip the lane.
		_, outputs, _ := g.verdict("HEAD")
		if strings.Contains(outputs["skip"], `"`+lane+`"`) {
			t.Errorf("skip = %s", outputs["skip"])
		}
	})
	t.Run("unless a finished proof will do", func(t *testing.T) {
		g := gateFor(t, repo)
		g.prove("HEAD")
		g.stillRunning("HEAD", lane, 1)
		g.requireDecisions("HEAD", map[decision][]string{reused: allLaneIDs()})
	})
	t.Run("and a job run again is not yet proved", func(t *testing.T) {
		g := gateFor(t, repo)
		g.stillRunning("HEAD", lane, 2)
		g.requireDecisions("HEAD", wait)
	})
	t.Run("but not once the check has failed", func(t *testing.T) {
		g := gateFor(t, repo)
		ended(g, g.newRun(1), "failure")
		g.stillRunning("HEAD", lane, 1)
		g.requireDecisions("HEAD", again)
	})
	t.Run("nor for a run that ended otherwise", func(t *testing.T) {
		for _, conclusion := range []string{"failure", "cancelled", "timed_out"} {
			g := gateFor(t, repo)
			run := g.stillRunning("HEAD", lane, 1)
			g.runs[0].Status = "completed"
			g.requireDecisions("HEAD", again)
			ended(g, run, conclusion)
			g.requireDecisions("HEAD", again)
		}
	})
	t.Run("nor for a run whose proofs would not count", func(t *testing.T) {
		for name, change := range map[string]func(*apiRun){
			"a fork's":                 func(run *apiRun) { run.HeadRepository.FullName = "someone/repo" },
			"another workflow's":       func(run *apiRun) { run.Path = ".github/workflows/docs.yml" },
			"one started again":        func(run *apiRun) { run.RunAttempt = 2 },
			"one GitHub does not list": func(run *apiRun) { run.ID += 100 },
		} {
			g := gateFor(t, repo)
			g.stillRunning("HEAD", lane, 1)
			change(&g.runs[0])
			if v, _, ok := g.verdict("HEAD"); !ok || len(v.decided(mustRun)) != len(catalog) {
				t.Errorf("%s: runs only %q", name, v.decided(mustRun))
			}
		}
	})
	t.Run("nor for a changed input", func(t *testing.T) {
		g := newGate(t)
		g.stillRunning("HEAD", lane, 1)
		g.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
		if v, _, _ := g.verdict("HEAD"); slices.Contains(v.decided(waiting), lane) {
			t.Error("waits for another key")
		}
	})
}

func TestAForeignOrForgedDocumentProvesNothing(t *testing.T) {
	repo := commitFixture(t)
	for name, forge := range map[string]func(g *gate, run *apiRun) (recorded apiRun){
		"a fork's branch": func(_ *gate, run *apiRun) apiRun {
			run.HeadRepository.FullName = "someone/repo"
			return *run
		},
		"another repository's run": func(_ *gate, run *apiRun) apiRun {
			run.Repository.FullName, run.HeadRepository.FullName = "someone/repo", "someone/repo"
			return *run
		},
		"a fork's run that says it is ours": func(_ *gate, run *apiRun) apiRun {
			recorded := *run
			run.HeadRepository.FullName = "someone/repo"
			return recorded
		},
		"a run GitHub does not list": func(g *gate, run *apiRun) apiRun {
			recorded := *run
			run.ID += 100
			return recorded
		},
		"another commit's run": func(_ *gate, run *apiRun) apiRun {
			recorded := *run
			run.HeadSHA = strings.Repeat("b", 40)
			return recorded
		},
		"an attempt GitHub has not seen": func(_ *gate, run *apiRun) apiRun {
			recorded := *run
			recorded.RunAttempt = 2
			return recorded
		},
		"another workflow": func(_ *gate, run *apiRun) apiRun {
			run.Path = ".github/workflows/docs.yml"
			return *run
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := gateFor(t, repo)
			run := g.newRun(1)
			listed := run
			recorded := forge(g, &listed)
			g.runs[0] = listed
			jobs := g.jobs(recorded)
			if recorded.RunAttempt > 1 {
				jobs.Jobs[0].RunAttempt = 1
			}
			g.proveWith("HEAD", recorded, jobs)
			v := g.requireDecisions("HEAD", map[decision][]string{mustRun: allLaneIDs()})
			if len(v.Refused) != 1 || v.Refused[0].Run != recorded.ID {
				t.Errorf("refused = %+v", v.Refused)
			}
		})
	}
}

// A document written before its run was re-run does not know how the later
// attempt ended.
func TestADocumentOlderThanItsRunsLastAttemptProvesNothing(t *testing.T) {
	g := newGate(t)
	g.prove("HEAD")
	g.runs[0].RunAttempt = 2
	g.requireDecisions("HEAD", map[decision][]string{mustRun: allLaneIDs()})
}

func TestAProofExpires(t *testing.T) {
	g := newGate(t)
	g.prove("HEAD")
	proved := g.now.Add(-time.Hour)
	g.now = proved.Add(proofLifetime - time.Second)
	g.requireDecisions("HEAD", map[decision][]string{reused: allLaneIDs()})
	g.now = proved.Add(proofLifetime)
	g.requireDecisions("HEAD", map[decision][]string{mustRun: allLaneIDs()})
}

// A proof from the future means a clock is wrong, and then no proof's age
// means anything.
func TestAProofFromTheFutureStopsTheVerdict(t *testing.T) {
	g := newGate(t)
	g.prove("HEAD")
	proved := g.now.Add(-time.Hour)
	g.now = proved.Add(-clockTolerance)
	g.requireDecisions("HEAD", map[decision][]string{reused: allLaneIDs()})
	g.now = proved.Add(-clockTolerance - time.Second)
	if _, _, ok := g.verdict("HEAD"); ok {
		t.Error("a verdict was given")
	}
}

// A document that cannot be read whole may hold the failure that matters, so
// one of them stops the verdict even beside a good one.
func TestAnUnreadableDocumentStopsTheVerdict(t *testing.T) {
	edit := func(change func(doc map[string]any)) func(string) string {
		return func(good string) string {
			var doc map[string]any
			if err := json.Unmarshal([]byte(good), &doc); err != nil {
				t.Fatal(err)
			}
			change(doc)
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
	}
	repo := commitFixture(t)
	firstProof := func(doc map[string]any) map[string]any { return doc["proofs"].([]any)[0].(map[string]any) }
	for name, damage := range map[string]func(good string) string{
		"truncated":         func(good string) string { return good[:len(good)/2] },
		"empty":             func(string) string { return "" },
		"followed by more":  func(good string) string { return good + good },
		"not a document":    func(string) string { return "[]" },
		"a later format":    edit(func(doc map[string]any) { doc["format"] = proofFormat + 1 }),
		"no format":         edit(func(doc map[string]any) { delete(doc, "format") }),
		"an unknown field":  edit(func(doc map[string]any) { doc["void"] = true }),
		"no tree":           edit(func(doc map[string]any) { doc["tree"] = "" }),
		"an unknown result": edit(func(doc map[string]any) { firstProof(doc)["outcome"] = "maybe" }),
		"no key":            edit(func(doc map[string]any) { firstProof(doc)["key"] = "" }),
		"no time":           edit(func(doc map[string]any) { delete(firstProof(doc), "completed_at") }),
		"a check with two keys": edit(func(doc map[string]any) {
			again := maps.Clone(firstProof(doc))
			again["key"], again["job"] = strings.Repeat("0", 64), 1
			doc["proofs"] = append(doc["proofs"].([]any), again)
		}),
		"a job listed twice": edit(func(doc map[string]any) {
			doc["proofs"] = append(doc["proofs"].([]any), firstProof(doc))
		}),
	} {
		t.Run(name, func(t *testing.T) {
			g := gateFor(t, repo)
			g.prove("HEAD")
			if _, _, ok := g.verdict("HEAD"); !ok {
				t.Fatal("the verdict failed before the damage")
			}
			good, err := os.ReadFile(filepath.Join(g.proofs, g.documents()[0].Name()))
			if err != nil {
				t.Fatal(err)
			}
			g.store(damage(string(good)))
			if _, _, ok := g.verdict("HEAD"); ok {
				t.Error("a verdict was given")
			}
		})
	}
}

// A list that misses a job, or a whole attempt, may miss the failure.
func TestRecordNeedsEveryJobOfEveryAttempt(t *testing.T) {
	g := newGate(t)
	run := g.newRun(2)
	whole := g.jobs(run, "native")
	if g.record("HEAD", run, whole) == "" {
		t.Fatal("the whole list was refused")
	}
	half := len(whole.Jobs) / 2
	first, second := whole, whole
	first.Jobs, second.Jobs = whole.Jobs[:half], whole.Jobs[half:]
	if g.record("HEAD", run, first, second) == "" {
		t.Error("the whole list was refused in two pages")
	}
	if g.record("HEAD", run, first) != "" {
		t.Error("one page of two was believed")
	}
	if g.record("HEAD", run) != "" {
		t.Error("an empty list was believed")
	}
	if g.record("HEAD", run, g.jobs(run)) != "" {
		t.Error("a list without the first attempt was believed")
	}
	other := g.jobs(run, "native")
	other.Jobs[0].RunID++
	if g.record("HEAD", run, other) != "" {
		t.Error("another run's job was believed")
	}
}

// The jobs API names a job only by its display name, so a second job with a
// lane's name could earn the lane a proof.
// A lane whose job splits its work over a matrix the catalog does not list is
// proved by all of the parts or not at all.
func TestALaneSplitIntoPartsNeedsEveryPart(t *testing.T) {
	const lane = "native"
	split := strings.Replace(fixtureWorkflow(), "  native:\n",
		"  native:\n    name: native / ${{ matrix.part }}\n    strategy: {matrix: {part: [checks, tests-1, tests-2]}}\n", 1)
	for name, tc := range map[string]struct {
		conclusions map[string]string
		// expired is a part that passed longer ago than a proof lasts.
		expired string
		want    decision
	}{
		"one is still running":               {map[string]string{"checks": "success", "tests-1": "", "tests-2": "success"}, "", waiting},
		"one is running and one failed":      {map[string]string{"checks": "success", "tests-1": "", "tests-2": "failure"}, "", mustRun},
		"one is running and one was skipped": {map[string]string{"checks": "skipped", "tests-1": "", "tests-2": "success"}, "", mustRun},
		"every part passed":                  {map[string]string{"checks": "success", "tests-1": "success", "tests-2": "success"}, "", reused},
		"one passed too long ago":            {map[string]string{"checks": "success", "tests-1": "success", "tests-2": "success"}, "tests-1", mustRun},
		"one was skipped":                    {map[string]string{"checks": "success", "tests-1": "skipped", "tests-2": "success"}, "", mustRun},
		"one never ran":                      {map[string]string{"checks": "success", "tests-1": "success"}, "", mustRun},
		"one failed":                         {map[string]string{"checks": "success", "tests-1": "failure", "tests-2": "success"}, "", mustRun},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGate(t)
			g.commit(map[string]*string{workflowFile: &split})
			run := g.newRun(1)
			jobs := g.jobs(run)
			whole := slices.IndexFunc(jobs.Jobs, func(job apiJob) bool { return job.Name == lane })
			unsplit := jobs.Jobs[whole]
			jobs.Jobs = slices.Delete(jobs.Jobs, whole, whole+1)
			for _, name := range slices.Sorted(maps.Keys(tc.conclusions)) {
				part := unsplit
				part.ID, part.Name, part.Conclusion = run.ID*1000+500+int64(len(jobs.Jobs)), lane+" / "+name, tc.conclusions[name]
				if part.Conclusion == "" {
					part.Status, part.CompletedAt = "in_progress", time.Time{}
					g.runs[0].Status = "in_progress"
				}
				if name == tc.expired {
					part.StartedAt, part.CompletedAt = part.StartedAt.Add(-proofLifetime), part.CompletedAt.Add(-proofLifetime)
				}
				jobs.Jobs = append(jobs.Jobs, part)
			}
			jobs.TotalCount = len(jobs.Jobs)
			g.proveWith("HEAD", run, jobs)
			want := map[decision][]string{reused: allLaneIDs()}
			if tc.want != reused {
				want = map[decision][]string{reused: without(allLaneIDs(), lane), tc.want: {lane}}
			}
			g.requireDecisions("HEAD", want)
		})
	}
}

func TestRecordRefusesAWorkflowWhereTwoJobsShareALanesName(t *testing.T) {
	g := newGate(t)
	impostor := fixtureWorkflow() + "  impostor:\n    name: race-root-parts / hub\n"
	g.commit(map[string]*string{workflowFile: &impostor})
	run := g.newRun(1)
	if g.record("HEAD", run, g.jobs(run)) != "" {
		t.Error("the run was believed")
	}
}

// Two pull requests prove their merges with the tip ahead of time: what each
// still needs is exactly what no proof covers, and one that conflicts has no
// tree to prove.
func TestAheadListsWhatEachMergeStillNeeds(t *testing.T) {
	g := newGate(t)
	branch := func(name string, edits map[string]*string) string {
		gittest.Run(t, g.repo, "checkout", "-q", "-B", name, "main")
		return g.commit(edits)
	}
	native := branch("native", map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	leaf := branch("leaf", map[string]*string{"agent/leaf/leaf.go": new("package leaf\n")})
	clash := branch("clash", map[string]*string{"llm/llm.go": new("package llm\n\nconst A = 1\n")})
	gittest.Run(t, g.repo, "checkout", "-q", "main")
	tip := g.commit(map[string]*string{"llm/llm.go": new("package llm\n\nconst A = 2\n")})
	g.prove(tip)

	var stdout, stderr strings.Builder
	code := Run([]string{
		"ahead", "--repo", g.repo, "--tip", tip, "--proofs", g.proofs, "--repository", ownRepository,
		"--runs", g.writeJSON(g.runs[0]), "--now", g.now.Format(time.RFC3339), native, leaf, clash,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
	}
	plans, err := readJSONValues[aheadPlan](g.writeFile(stdout.String()))
	if err != nil || len(plans) != 3 {
		t.Fatalf("plans = %+v, %v", plans, err)
	}
	if got := plans[0]; got.Head != native || !slices.Contains(got.Needs, "native") || slices.Contains(got.Needs, "tests-parts/nonroot") {
		t.Errorf("the native change needs %q", got.Needs)
	}
	if got := plans[1]; got.Head != leaf || !slices.Contains(got.Needs, "tests-parts/nonroot") || slices.Contains(got.Needs, "native") {
		t.Errorf("the leaf change needs %q", got.Needs)
	}
	if got := plans[2]; !got.Conflict || got.Tree != "" {
		t.Errorf("the conflicting change was planned: %+v", got)
	}

	// What a run is already proving needs no second start.
	g.stillRunning(plans[0].Tree, "native", 1)
	stdout.Reset()
	code = Run([]string{
		"ahead", "--repo", g.repo, "--tip", tip, "--proofs", g.proofs, "--repository", ownRepository,
		"--runs", g.writeJSON(map[string]any{"workflow_runs": g.runs}), "--now", g.now.Format(time.RFC3339), native,
	}, &stdout, &stderr)
	plans[0].Needs = []string{}
	if again, err := readJSONValues[aheadPlan](g.writeFile(stdout.String())); code != 0 || err != nil || !reflect.DeepEqual(again, plans[:1]) {
		t.Errorf("exit %d, plans = %+v, %v", code, again, err)
	}

	// The queue then builds the same tree, and its proof covers it.
	gittest.Run(t, g.repo, "merge", "-q", "--no-ff", "-m", "merge", native)
	merged := strings.TrimSpace(gittest.Run(t, g.repo, "rev-parse", "HEAD^{tree}"))
	if merged != plans[0].Tree {
		t.Errorf("the merge has tree %s, and %s was planned", merged, plans[0].Tree)
	}
}
