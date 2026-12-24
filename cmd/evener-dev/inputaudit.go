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

Runs each package's gate tests under strace and compares every repository file
they touch, and every file their binary is built from, with the changes
cmd/evener-cilanes ties to the package. Exits 1, naming the file and the test,
when a change to a file a test depends on would skip a CI lane that runs the
test. Exits 2 when a package could not be observed. Linux only.

`

func inputAuditMain(args []string) int {
	return runInputAudit(args, os.Stdout, os.Stderr)
}

func runInputAudit(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("input-audit", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repo := flags.String("repo", ".", "repository root")
	selected := inputaudit.GateTests()
	flags.StringVar(&selected.Run, "run", selected.Run, "run the tests matching this pattern")
	flags.StringVar(&selected.Skip, "skip", selected.Skip, "leave out the tests matching this pattern")
	each := flags.Bool("each-test", false, "run every top-level test in its own process, for one observation per test")
	observations := flags.String("json", "", "write every observation to this file, one JSON object a line")
	flags.Usage = func() {
		_, _ = fmt.Fprint(stderr, inputAuditUsage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "input-audit: %v\n", err)
		return 2
	}
	record := io.Discard
	if *observations != "" {
		f, err := os.Create(*observations)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = f.Close() }()
		record = f
	}
	dir, err := scratch.Acquire("evener-input-audit", stderr)
	if err != nil {
		return fail(err)
	}
	defer dir.Release()
	ctx := context.Background()
	auditor, err := inputaudit.New(ctx, *repo, dir.Path())
	if err != nil {
		return fail(err)
	}
	packages, err := auditor.Packages(ctx, flags.Args())
	if err != nil {
		return fail(err)
	}
	undeclared, unobserved := 0, 0
	var writeErr error
	for _, pkg := range packages {
		err := auditor.Audit(ctx, pkg, selected, *each, func(o *inputaudit.Observation, found []inputaudit.Finding) {
			if o != nil {
				writeErr = errors.Join(writeErr, json.NewEncoder(record).Encode(o))
				reportObservation(stdout, o)
			}
			for _, f := range found {
				undeclared++
				_, _ = fmt.Fprintf(stdout, "UNDECLARED %s\n  touched by %s %s (%s)\n  a change to it skips %s\n",
					f.File, f.Package, f.Test, f.How, strings.Join(f.SkippedLanes, ", "))
			}
		})
		if err != nil {
			unobserved++
			_ = fail(fmt.Errorf("%s: %w", pkg, err))
		}
	}
	if writeErr != nil {
		return fail(writeErr)
	}
	_, _ = fmt.Fprintf(stdout, "%d packages, %d undeclared inputs, %d packages not observed\n", len(packages), undeclared, unobserved)
	switch {
	case unobserved > 0:
		return 2
	case undeclared > 0:
		return 1
	}
	return 0
}

// reportObservation prints one line for a run, and names the tests whose
// inputs it could not show in full.
func reportObservation(w io.Writer, o *inputaudit.Observation) {
	name := o.Package
	if o.Test != "" {
		name += " " + o.Test
	}
	_, _ = fmt.Fprintf(w, "%s: %d tests in %.1fs, %d repository paths, %d git paths, %d programs, %d network peers\n",
		name, o.Ran, o.Seconds, len(o.Repo), len(o.Git), len(o.Programs), len(o.Network))
	for _, test := range o.Skipped {
		_, _ = fmt.Fprintf(w, "  unobserved, skipped: %s\n", test)
	}
	for _, test := range o.Failed {
		_, _ = fmt.Fprintf(w, "  observed in part, failed: %s\n", test)
	}
}
