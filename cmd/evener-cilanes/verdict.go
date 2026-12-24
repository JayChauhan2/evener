package cilanes

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// proofLifetime bounds how old a proof may be when it is reused: the
	// runner image, the network and the clock are not part of a key.
	proofLifetime = 72 * time.Hour
	// clockTolerance allows for GitHub's clock running ahead of the
	// runner's. A proof further in the future means a clock is wrong, and
	// no proof's age can be trusted.
	clockTolerance = 2 * time.Minute
)

type decision string

const (
	// reused means a proof stands in for running the check.
	reused decision = "reused"
	// waiting means a run still going is proving the check on this very key.
	// Its job's end decides: a pass is as good as a finished proof, and after
	// any other end, or when the caller will wait no longer, the check runs.
	waiting decision = "wait"
	// mustRun means neither does.
	mustRun decision = "run"
	// disputed means the check has both passed and failed on this very
	// key. It runs, and it is unreliable.
	disputed decision = "disputed"
)

// verdict is what the gate owes one tree.
type verdict struct {
	Engine string         `json:"engine"`
	Tree   string         `json:"tree"`
	At     time.Time      `json:"at"`
	Checks []checkVerdict `json:"checks"`
	// Refused are the proof documents that prove nothing passed.
	Refused []refusedDocument `json:"refused"`
}

type refusedDocument struct {
	Run    int64  `json:"run"`
	Reason string `json:"reason"`
}

type checkVerdict struct {
	Check    string   `json:"check"`
	Key      string   `json:"key"`
	Decision decision `json:"decision"`
	// Reason says why the check runs: no-proof, failed, disputed, expired,
	// or superseded, when its run has a later attempt the document lacks.
	Reason string `json:"reason,omitempty"`
	// Proof is the proof that is reused, the running job to wait for or,
	// when the check runs despite having some, the newest of them.
	Proof *provenance `json:"proof,omitempty"`
	// Cause compares a check that has no proof with the nearest tree that
	// has one.
	Cause *cause `json:"cause,omitempty"`
}

// provenance names the job behind a proof.
type provenance struct {
	Run     int64  `json:"run"`
	Attempt int    `json:"attempt"`
	Job     int64  `json:"job"`
	Event   string `json:"event"`
	Tree    string `json:"tree"`
	// AgeSeconds is how long ago the job ended or, if it is running, began.
	AgeSeconds int64 `json:"age_seconds"`
}

type cause struct {
	Run  int64  `json:"run"`
	Tree string `json:"tree"`
	// File is the first input that differs, and Files counts them all.
	File  string `json:"file"`
	Files int    `json:"files"`
}

// evidence is everything the gate was handed to judge a tree with.
type evidence struct {
	documents  []proofDocument
	repository string
	// runs is GitHub's record of the runs, by id.
	runs map[int64]apiRun
	now  time.Time
}

// citedProof is a proof with the document it came from.
type citedProof struct {
	proof
	doc *proofDocument
}

func (c citedProof) provenance(now time.Time) *provenance {
	return &provenance{
		Run: c.doc.Run.ID, Attempt: c.Attempt, Job: c.Job, Event: c.doc.Run.Event, Tree: c.doc.Tree,
		AgeSeconds: max(0, int64(now.Sub(c.at()).Seconds())),
	}
}

// at is when the job ended or, if it is running, began.
func (p proof) at() time.Time {
	if p.Outcome == running {
		return p.StartedAt
	}
	return p.CompletedAt
}

// judge decides each check of the tree with these keys. A check is reused
// only when its key has a proof that it passed, from a run of this
// repository's own branches, no older than proofLifetime, and no proof that
// it failed. A failure counts however old it is. A check with neither waits
// when a run of the same standing is still proving its key.
//
// The answer is for a merge group, whose own run checks less than a pull
// request's: go-dependency-review passes without looking, and web-unit and
// tests-parts only warn about their time budgets. So a pull request must not
// be judged by the proofs merge groups leave.
func judge(treeID string, keys map[string]string, e evidence) (verdict, error) {
	v := verdict{Engine: engineVersion(), Tree: treeID, At: e.now, Refused: []refusedDocument{}}
	byKey := map[string][]citedProof{}
	for i := range e.documents {
		doc := &e.documents[i]
		reason := doc.refusal(e.repository, e.runs)
		if reason != "" {
			v.Refused = append(v.Refused, refusedDocument{Run: doc.Run.ID, Reason: reason})
		}
		for _, p := range doc.Proofs {
			// A list of runs that has dropped an old one must not hide that
			// it failed.
			if reason != "" && (reason != runUnknown || p.Outcome != failed) {
				continue
			}
			if p.at().After(e.now.Add(clockTolerance)) {
				return verdict{}, fmt.Errorf("run %d proved %s at %s, and it is %s", doc.Run.ID, p.Check, p.at(), e.now)
			}
			byKey[p.Key] = append(byKey[p.Key], citedProof{p, doc})
		}
	}
	for _, l := range catalog {
		key := keys[l.id()]
		check := checkVerdict{Check: l.id(), Key: key, Decision: mustRun}
		proofs := byKey[key]
		slices.SortStableFunc(proofs, func(a, b citedProof) int { return b.at().Compare(a.at()) })
		first := func(is func(citedProof) bool) *provenance {
			if i := slices.IndexFunc(proofs, is); i >= 0 {
				return proofs[i].provenance(e.now)
			}
			return nil
		}
		isPass := func(p citedProof) bool { return p.Check == l.id() && p.Outcome == passed }
		isCurrent := func(p citedProof) bool { return isPass(p) && e.now.Sub(p.CompletedAt) < proofLifetime }
		isLatest := func(p citedProof) bool { return p.doc.Run.Attempt == e.runs[p.doc.Run.ID].RunAttempt }
		isUsable := func(p citedProof) bool { return isCurrent(p) && isLatest(p) }
		// A document is a moment of its run, which may have ended since.
		isRunning := func(p citedProof) bool {
			return p.Outcome == running && isLatest(p) && e.runs[p.doc.Run.ID].Status != "completed"
		}
		failure := first(func(p citedProof) bool { return p.Outcome == failed })
		switch {
		case failure != nil && first(isPass) != nil:
			check.Decision, check.Reason, check.Proof = disputed, "disputed", failure
		case failure != nil:
			check.Reason, check.Proof = "failed", failure
		case first(isUsable) != nil:
			check.Decision, check.Proof = reused, first(isUsable)
		case first(isRunning) != nil:
			check.Decision, check.Proof = waiting, first(isRunning)
		case first(isCurrent) != nil:
			check.Reason, check.Proof = "superseded", first(isCurrent)
		case first(isPass) != nil:
			check.Reason, check.Proof = "expired", first(isPass)
		default:
			check.Reason = "no-proof"
		}
		v.Checks = append(v.Checks, check)
	}
	return v, nil
}

// plan is the verdict as the lanes that still have to run. A lane that could
// wait is one of them: the outputs have no word for waiting, and running it is
// always right.
func (v verdict) plan() plan {
	p := plan{why: map[string]string{}}
	for _, check := range v.Checks {
		if check.Decision == reused {
			continue
		}
		p.why[check.Check] = cmp.Or(check.Reason, string(check.Decision))
		if check.Cause != nil && check.Cause.File != "" {
			p.why[check.Check] = check.Cause.File
		}
	}
	return p
}

// explain finds, for each check with no proof, the tree nearest to this one
// that has one, and the first input that differs. It only informs, so a tree
// this repository does not hold, or cannot compare, is passed over.
func (v *verdict) explain(a *analysis, e evidence, repo string, cache *factCache) {
	var near []*proofDocument
	for i := range e.documents {
		if doc := &e.documents[i]; doc.refusal(e.repository, e.runs) == "" {
			near = append(near, doc)
		}
	}
	distance := treeDistances(repo, near, a.tree.id)
	near = slices.DeleteFunc(near, func(doc *proofDocument) bool { _, ok := distance[doc.Tree]; return !ok })
	slices.SortStableFunc(near, func(x, y *proofDocument) int { return cmp.Compare(distance[x.Tree], distance[y.Tree]) })
	analyses := map[string]*analysis{}
	for i := range v.Checks {
		check := &v.Checks[i]
		if check.Reason != "no-proof" {
			continue
		}
		proved := slices.IndexFunc(near, func(doc *proofDocument) bool {
			return slices.ContainsFunc(doc.Proofs, func(p proof) bool { return p.Check == check.Check && p.Outcome == passed })
		})
		if proved < 0 {
			continue
		}
		doc := near[proved]
		before, ok := analyses[doc.Tree]
		if !ok {
			before, _ = analyze(repo, doc.Tree, cache)
			analyses[doc.Tree] = before
		}
		if before == nil {
			continue
		}
		differing := differingInputs(before, a, i)
		check.Cause = &cause{Run: doc.Run.ID, Tree: doc.Tree, Files: len(differing)}
		if len(differing) > 0 {
			check.Cause.File = differing[0]
		}
	}
}

// treeDistances counts the files that differ between tree and the tree of
// each document, by tree id. It leaves out a tree the repository lacks.
func treeDistances(repo string, docs []*proofDocument, tree string) map[string]int {
	var pairs strings.Builder
	for _, doc := range docs {
		pairs.WriteString(doc.Tree + " " + tree + "\n")
	}
	out, err := gitReading(repo, pairs.String(), "diff-tree", "--stdin", "-r", "--name-only", "--no-renames")
	if err != nil {
		return nil
	}
	// Each comparison is its pair of trees on one line, then a line a file.
	distance, from := map[string]int{}, ""
	for line := range strings.Lines(out) {
		if pair, ok := strings.CutSuffix(line, " "+tree+"\n"); ok && objectID.MatchString(pair) {
			from = pair
			distance[from] = 0
		} else {
			distance[from]++
		}
	}
	return distance
}

// differingInputs lists the inputs of catalog[lane] that are not the same
// file in both trees.
func differingInputs(before, after *analysis, lane int) []string {
	differing := map[string]bool{}
	old := map[string]treeFile{}
	for _, file := range before.inputs(lane) {
		old[file] = before.tree.files[file]
		differing[file] = true
	}
	for _, file := range after.inputs(lane) {
		if old[file] == after.tree.files[file] {
			delete(differing, file)
		} else {
			differing[file] = true
		}
	}
	return slices.Sorted(maps.Keys(differing))
}

// writeReport lists each check with its decision and what decided it.
func (v verdict) writeReport(w io.Writer) error {
	for _, check := range v.Checks {
		detail := check.Reason
		if check.Proof != nil {
			detail = fmt.Sprintf("%s run %d, %s ago", check.Reason, check.Proof.Run, time.Duration(check.Proof.AgeSeconds)*time.Second)
		}
		if check.Cause != nil {
			detail = fmt.Sprintf("%s (%d files differ from run %d)", check.Cause.File, check.Cause.Files, check.Cause.Run)
		}
		if _, err := fmt.Fprintf(w, "%-8s %-28s %s\n", check.Decision, check.Check, detail); err != nil {
			return err
		}
	}
	for _, r := range v.Refused {
		if _, err := fmt.Fprintf(w, "refused  run %d: %s\n", r.Run, r.Reason); err != nil {
			return err
		}
	}
	return nil
}

func (v verdict) writeJSON(w io.Writer) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(v)
}
