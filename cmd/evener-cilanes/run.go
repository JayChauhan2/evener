// Package cilanes decides which CI lanes a pull request can skip. It reads
// the change between a base revision and HEAD, the go.work modules' import
// graph, and the paths Go source names, and prints the skippable jobs and
// matrix cells as GitHub step outputs for .github/workflows/ci.yml.
//
// A lane is skipped only when the change provably cannot reach it; every
// path the rules cannot place runs every lane. CI runs it on pull requests
// alone: merge groups and pushes to main run every lane. Its main lives in
// ./bin, apart from cmd/evener-dev/bin, because the CI job that runs it gates
// every lane and must build in seconds.
//
// Run it locally to preview a branch's plan:
//
//	go run ./cmd/evener-cilanes/bin --base origin/main
//
// docs/developing-evener/testing.md ("Pull Requests Skip Lanes a Change
// Cannot Reach") describes the rules.
package cilanes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Run runs the command args name: one of commands, or, with no command name,
// the pull request plan. On any failure it returns nonzero and writes nothing
// to stdout, so the workflow runs every lane.
func Run(args []string, stdout, stderr io.Writer) int {
	run := planCommand
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		named, ok := commands[args[0]]
		if !ok {
			_, _ = fmt.Fprintf(stderr, "evener-cilanes: no command %q; there are %s\n", args[0],
				strings.Join(slices.Sorted(maps.Keys(commands)), ", "))
			return 2
		}
		run, args = named, args[1:]
	}
	var out bytes.Buffer
	err := run(args, &out, stderr)
	if err == nil {
		_, err = stdout.Write(out.Bytes())
	}
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usage):
		return 2
	default:
		_, _ = fmt.Fprintf(stderr, "evener-cilanes: %v\n", err)
		return 1
	}
}

// commands are the subcommands. Each writes its answer to out, which Run
// delivers only if the command succeeds, and its explanation to report.
var commands = map[string]func(args []string, out, report io.Writer) error{
	"ahead":   aheadCommand,
	"keys":    keysCommand,
	"record":  recordCommand,
	"verdict": verdictCommand,
}

// usageError reports arguments a command cannot run with. The command has
// already said what is wrong.
type usageError struct{}

func (usageError) Error() string { return "usage" }

// commandLine is one command's flags, with those every command shares.
type commandLine struct {
	*flag.FlagSet
	repo  *string
	cache *string
}

func newCommandLine(usage, purpose string, report io.Writer) commandLine {
	flags := flag.NewFlagSet("evener-cilanes", flag.ContinueOnError)
	flags.SetOutput(report)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(report, "usage: evener-cilanes %s\n%s\n", usage, purpose)
		flags.PrintDefaults()
	}
	return commandLine{
		FlagSet: flags,
		repo:    flags.String("repo", ".", "repository root"),
		cache:   flags.String("cache", "", "file holding what earlier runs read from source files; it is updated"),
	}
}

// parse parses args and checks the condition the command needs.
func (c commandLine) parse(args []string, valid func() bool) error {
	if err := c.Parse(args); err != nil {
		return usageError{}
	}
	if !valid() {
		c.Usage()
		return usageError{}
	}
	return nil
}

func planCommand(args []string, out, report io.Writer) error {
	line := newCommandLine("--base REV [--repo DIR] [--cache FILE]",
		"Prints the CI lanes the change base...HEAD can skip, as GitHub step outputs.", report)
	base := line.String("base", "", "base revision; the change is base...HEAD (required)")
	if err := line.parse(args, func() bool { return *base != "" && line.NArg() == 0 }); err != nil {
		return err
	}
	return classify(*line.repo, *base, *line.cache, out, report)
}

// treeKeys is the keys command's answer for one revision.
type treeKeys struct {
	Revision string `json:"revision"`
	Tree     string `json:"tree"`
	// Keys maps each check to its key.
	Keys map[string]string `json:"keys"`
}

func keysCommand(args []string, out, report io.Writer) error {
	line := newCommandLine("keys [--inputs CHECK] [--repo DIR] [--cache FILE] REV...",
		"Prints the key of every check for each revision, one JSON object a line.", report)
	inputs := line.String("inputs", "", "instead, list the files this check's result can depend on")
	if err := line.parse(args, func() bool { return line.NArg() > 0 }); err != nil {
		return err
	}
	lane := slices.IndexFunc(catalog, func(l lane) bool { return l.id() == *inputs })
	if *inputs != "" && lane < 0 {
		return fmt.Errorf("no check %q", *inputs)
	}
	cache := openFactCache(*line.cache)
	encoder := json.NewEncoder(out)
	for _, rev := range line.Args() {
		a, err := analyze(*line.repo, rev, cache)
		if err != nil {
			return err
		}
		if *inputs != "" {
			for _, file := range a.inputs(lane) {
				_, _ = fmt.Fprintln(out, file)
			}
			continue
		}
		keys, err := a.keys()
		if err != nil {
			return err
		}
		if err := encoder.Encode(treeKeys{Revision: rev, Tree: a.tree.id, Keys: keys}); err != nil {
			return err
		}
	}
	return cache.save(*line.cache)
}

func recordCommand(args []string, out, report io.Writer) error {
	line := newCommandLine("record --run FILE --jobs FILE [--tree REV] [--repo DIR] [--cache FILE]",
		"Prints the proofs a workflow run earned, from GitHub's API objects for the run and its jobs in every attempt.", report)
	rev := line.String("tree", "HEAD", "the commit or tree the run checked out")
	runFile := line.String("run", "", "GitHub's workflow run object (required)")
	jobsFile := line.String("jobs", "", "GitHub's list of the run's jobs, with filter=all (required)")
	if err := line.parse(args, func() bool { return *runFile != "" && *jobsFile != "" && line.NArg() == 0 }); err != nil {
		return err
	}
	runs, err := readRuns(*runFile)
	if err != nil {
		return err
	}
	if len(runs) != 1 {
		return fmt.Errorf("%s holds %d workflow runs, not one", *runFile, len(runs))
	}
	pages, err := readJSONValues[apiJobs](*jobsFile)
	if err != nil {
		return err
	}
	cache := openFactCache(*line.cache)
	a, err := analyze(*line.repo, *rev, cache)
	if err != nil {
		return err
	}
	for _, run := range runs {
		doc, err := recordProofs(a, run.proofRun(), pages)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(out).Encode(doc); err != nil {
			return err
		}
	}
	return cache.save(*line.cache)
}

// evidenceFlags are the flags of the commands that judge a tree.
type evidenceFlags struct{ proofs, runs, repository, now *string }

func addEvidenceFlags(line commandLine) evidenceFlags {
	return evidenceFlags{
		proofs:     line.String("proofs", "", "directory of the proof documents to judge with (required)"),
		runs:       line.String("runs", "", "GitHub's record of the runs that wrote them (required)"),
		repository: line.String("repository", "", "owner/name of the repository whose runs count (required)"),
		now:        line.String("now", "", "judge as of this RFC 3339 time instead of the present"),
	}
}

func (f evidenceFlags) given() bool { return *f.proofs != "" && *f.runs != "" && *f.repository != "" }

// read reads every document in the directory. One it cannot read is an
// error, not a gap: it could hold a failure.
func (f evidenceFlags) read() (evidence, error) {
	e := evidence{repository: *f.repository, now: time.Now().UTC()}
	if *f.now != "" {
		now, err := time.Parse(time.RFC3339, *f.now)
		if err != nil {
			return e, err
		}
		e.now = now
	}
	var err error
	if e.runs, err = readRuns(*f.runs); err != nil {
		return e, err
	}
	entries, err := os.ReadDir(*f.proofs)
	if err != nil {
		return e, err
	}
	for _, entry := range entries {
		doc, err := readProofDocument(filepath.Join(*f.proofs, entry.Name()))
		if err != nil {
			return e, err
		}
		e.documents = append(e.documents, doc)
	}
	return e, nil
}

func verdictCommand(args []string, out, report io.Writer) error {
	line := newCommandLine("verdict --proofs DIR --runs FILE --repository OWNER/NAME [--tree REV] [--json FILE] [--repo DIR] [--cache FILE]",
		"Prints the CI lanes that proofs let a merge candidate skip, as GitHub step outputs.", report)
	rev := line.String("tree", "HEAD", "the candidate's commit or tree")
	jsonFile := line.String("json", "", "also write the whole verdict to this file")
	flags := addEvidenceFlags(line)
	if err := line.parse(args, func() bool { return flags.given() && line.NArg() == 0 }); err != nil {
		return err
	}
	e, err := flags.read()
	if err != nil {
		return err
	}
	cache := openFactCache(*line.cache)
	a, err := analyze(*line.repo, *rev, cache)
	if err != nil {
		return err
	}
	keys, err := a.keys()
	if err != nil {
		return err
	}
	v, err := judge(a.tree.id, keys, e)
	if err != nil {
		return err
	}
	v.explain(a, e, *line.repo, cache)
	if err := v.writeReport(report); err != nil {
		return err
	}
	if *jsonFile != "" {
		var data bytes.Buffer
		if err := v.writeJSON(&data); err != nil {
			return err
		}
		if err := os.WriteFile(*jsonFile, data.Bytes(), 0o644); err != nil {
			return err
		}
	}
	if err := v.plan().writeOutputs(out); err != nil {
		return err
	}
	return cache.save(*line.cache)
}

// aheadPlan is what proving one pull request on top of the tip would run.
type aheadPlan struct {
	Head string `json:"head"`
	// Tree is the tree the merge queue would build from them, or empty when
	// they conflict.
	Tree     string `json:"tree,omitempty"`
	Conflict bool   `json:"conflict,omitempty"`
	// Needs are the checks no proof covers and no run is proving.
	Needs []string `json:"needs"`
}

func aheadCommand(args []string, out, report io.Writer) error {
	line := newCommandLine("ahead --tip REV --proofs DIR --runs FILE --repository OWNER/NAME [--repo DIR] [--cache FILE] HEAD...",
		"Prints, for each pull request head, the checks that have no proof once it is merged onto the tip, one JSON object a line.", report)
	tip := line.String("tip", "", "the commit the next candidate will be built on (required)")
	flags := addEvidenceFlags(line)
	if err := line.parse(args, func() bool { return *tip != "" && flags.given() && line.NArg() > 0 }); err != nil {
		return err
	}
	e, err := flags.read()
	if err != nil {
		return err
	}
	cache := openFactCache(*line.cache)
	encoder := json.NewEncoder(out)
	for _, head := range line.Args() {
		p := aheadPlan{Head: head, Needs: []string{}}
		merged, err := git(*line.repo, "merge-tree", "--write-tree", "--no-messages", *tip, head)
		var exit *exec.ExitError
		switch {
		case errors.As(err, &exit) && exit.ExitCode() == 1:
			p.Conflict = true
		case err != nil:
			return err
		default:
			a, err := analyze(*line.repo, strings.TrimSpace(merged), cache)
			if err != nil {
				return err
			}
			keys, err := a.keys()
			if err != nil {
				return err
			}
			v, err := judge(a.tree.id, keys, e)
			if err != nil {
				return err
			}
			p.Tree = a.tree.id
			for _, check := range v.Checks {
				if check.Decision == mustRun || check.Decision == disputed {
					p.Needs = append(p.Needs, check.Check)
				}
			}
		}
		if err := encoder.Encode(p); err != nil {
			return err
		}
	}
	return cache.save(*line.cache)
}

func classify(repo, base, cacheFile string, outputs, report io.Writer) error {
	// --no-renames lists a moved file under both names, so the package it
	// left counts as changed too.
	changed, err := gitPaths(repo, "diff", "--name-only", "-z", "--no-renames", base+"...HEAD")
	if err != nil {
		return err
	}
	p, err := planChange(repo, changed, cacheFile)
	if err != nil {
		return err
	}
	if err := p.writeReport(report); err != nil {
		return err
	}
	return p.writeOutputs(outputs)
}

// planChange plans changed, loading the workspace only when no path already
// runs every lane: parsing it is most of the classifier's time.
func planChange(repo string, changed []string, cacheFile string) (plan, error) {
	if why, ok := runsEverything(changed); ok {
		return allLanes(why), nil
	}
	head, err := readGitTree(repo, "HEAD")
	if err != nil {
		return plan{}, err
	}
	cache := openFactCache(cacheFile)
	ws, err := loadWorkspace(head, cache)
	if err != nil {
		return plan{}, err
	}
	return planLanes(ws, changed), cache.save(cacheFile)
}

func gitPaths(repo string, args ...string) ([]string, error) {
	out, err := git(repo, args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// git runs git in dir and returns its standard output.
func git(dir string, args ...string) (string, error) { return gitReading(dir, "", args...) }

// gitReading is git with something to read on its standard input.
func gitReading(dir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
