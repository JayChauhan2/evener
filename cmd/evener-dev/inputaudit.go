// The input-audit subcommand holds the files Go tests really read against the
// ones cmd/evener-cilanes ties to them. The work is internal/devtool/inputaudit;
// this file is its command line.
package dev

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"primeradiant.com/evener/internal/devtool/inputaudit"
	"primeradiant.com/evener/internal/devtool/scratch"
)

const inputAuditUsage = `usage: evener-dev dev input-audit [flags] PACKAGE_PATTERN...
       evener-dev dev input-audit [flags] -lane LANE COMMAND [ARG...]
       evener-dev dev input-audit [flags] -from FILE

Runs each package's gate tests, or the command a CI lane runs, under strace and
compares every repository file they touch, and every file a test binary is built
from, with the changes cmd/evener-cilanes ties to them. Exits 1, naming the file
and the test, when a change to a file one of them depends on would skip a CI
lane that runs it. Exits 2 when a run could not be observed in full. Linux only.

`

func inputAuditMain(args []string) int {
	return runInputAudit(args, os.Stdout, os.Stderr)
}

// inputAudit prints findings as they come and counts what decides the exit code.
type inputAudit struct {
	auditor        *inputaudit.Auditor
	stdout, stderr io.Writer
	// record takes every observation as a line of JSON.
	record                 io.Writer
	undeclared, unobserved int
}

func runInputAudit(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("input-audit", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repo := flags.String("repo", ".", "repository root")
	selected := inputaudit.GateTests()
	flags.StringVar(&selected.Run, "run", selected.Run, "run the tests matching this pattern")
	flags.StringVar(&selected.Skip, "skip", selected.Skip, "leave out the tests matching this pattern")
	flags.Func("part", "run part K of N of each package's tests, as in 2/8", func(value string) error {
		_, err := fmt.Sscanf(value, "%d/%d", &selected.Part, &selected.Parts)
		if err == nil && (selected.Part < 1 || selected.Part > selected.Parts) {
			err = errors.New("want K/N with K from 1 to N")
		}
		return err
	})
	each := flags.Bool("each-test", false, "run every top-level test in its own process, for one observation per test")
	lane := flags.String("lane", "", "observe the command that follows as this CI lane's")
	from := flags.String("from", "", "judge the observations in this file, which -json wrote, instead of running anything")
	observations := flags.String("json", "", "write every observation to this file, one JSON object a line")
	flags.Usage = func() {
		_, _ = fmt.Fprint(stderr, inputAuditUsage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if (flags.NArg() == 0) != (*from != "") {
		flags.Usage()
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "input-audit: %v\n", err)
		return 2
	}
	audit := &inputAudit{stdout: stdout, stderr: stderr, record: io.Discard}
	if *observations != "" {
		f, err := os.Create(*observations)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = f.Close() }()
		audit.record = f
	}
	dir, err := scratch.Acquire("evener-input-audit", stderr)
	if err != nil {
		return fail(err)
	}
	defer dir.Release()
	ctx := context.Background()
	if audit.auditor, err = inputaudit.New(ctx, *repo, dir.Path()); err != nil {
		return fail(err)
	}
	switch {
	case *from != "":
		err = audit.recorded(*from)
	case *lane != "":
		o, found, laneErr := audit.auditor.AuditLane(ctx, *lane, flags.Args(), stderr)
		err = audit.observed(o, found)
		audit.incomplete(*lane, laneErr)
	default:
		err = audit.packages(ctx, flags.Args(), selected, *each)
	}
	if err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintf(stdout, "%d undeclared inputs, %d runs not observed in full\n", audit.undeclared, audit.unobserved)
	switch {
	case audit.unobserved > 0:
		return 2
	case audit.undeclared > 0:
		return 1
	}
	return 0
}

func (a *inputAudit) packages(ctx context.Context, patterns []string, selected inputaudit.Selection, each bool) error {
	packages, err := a.auditor.Packages(ctx, patterns)
	if err != nil {
		return err
	}
	var writeErr error
	for _, pkg := range packages {
		err := a.auditor.Audit(ctx, pkg, selected, each, func(o *inputaudit.Observation, found []inputaudit.Finding) {
			writeErr = errors.Join(writeErr, a.observed(o, found))
		})
		a.incomplete(pkg, err)
	}
	return writeErr
}

func (a *inputAudit) recorded(file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	for in := json.NewDecoder(f); ; {
		o := &inputaudit.Observation{}
		if err := in.Decode(o); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		found, incomplete := a.auditor.Judge(o)
		if err := a.observed(o, found); err != nil {
			return err
		}
		a.incomplete(observationName(o), incomplete)
	}
}

// observed records and prints one run, which is nil for what a test binary is
// built from, and the findings in it.
func (a *inputAudit) observed(o *inputaudit.Observation, found []inputaudit.Finding) error {
	for _, f := range found {
		a.undeclared++
		_, _ = fmt.Fprintf(a.stdout, "UNDECLARED %s\n  touched by %s (%s)\n  a change to it skips %s\n",
			f.File, strings.TrimSpace(f.Package+" "+f.Test), f.How, strings.Join(f.SkippedLanes, ", "))
	}
	if o == nil {
		return nil
	}
	_, _ = fmt.Fprintf(a.stdout, "%s: %d tests in %.1fs, %d repository paths, %d git paths, %d programs, %d network peers\n",
		observationName(o), o.Ran, o.Seconds, len(o.Repo), len(o.Git), len(o.Programs), len(o.Network))
	for _, program := range o.Left {
		_, _ = fmt.Fprintf(a.stdout, "  left running: %s\n", program)
	}
	for _, name := range o.Unplaced {
		_, _ = fmt.Fprintf(a.stdout, "  unobserved, in an unknown directory: %s\n", name)
	}
	for _, test := range o.Skipped {
		_, _ = fmt.Fprintf(a.stdout, "  unobserved, skipped: %s\n", test)
	}
	for _, test := range o.Failed {
		_, _ = fmt.Fprintf(a.stdout, "  observed in part, failed: %s\n", test)
	}
	return json.NewEncoder(a.record).Encode(o)
}

func (a *inputAudit) incomplete(name string, err error) {
	if err != nil {
		a.unobserved++
		_, _ = fmt.Fprintf(a.stderr, "input-audit: %s: %v\n", name, err)
	}
}

func observationName(o *inputaudit.Observation) string {
	if o.Lane != "" {
		return o.Lane
	}
	return strings.TrimSpace(o.Package + " " + o.Test)
}
