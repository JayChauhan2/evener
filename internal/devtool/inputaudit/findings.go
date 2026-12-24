package inputaudit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Finding is one file a run touched that the planner does not tie to it.
type Finding struct {
	// Package and Test name what touched it, the test when known. Both are
	// empty when a lane's command did.
	Package string
	Test    string
	File    string
	// How is the observation's note, or "compiled" for a file the test
	// binary is built from.
	How string
	// SkippedLanes are the CI lanes that run the package's tests, or the one
	// whose command ran, that a change to File alone would skip.
	SkippedLanes []string
}

// newEntry stands for a file added to a listed directory.
const newEntry = "input_audit_new_entry"

// findings holds an observation against the planner.
func (a *Auditor) findings(o *Observation) []Finding {
	var found []Finding
	for _, name := range slices.Sorted(maps.Keys(o.Repo)) {
		for _, file := range a.changesSeen(name, o.Repo[name]) {
			if o.Lane != "" {
				if a.declared.Skips(o.Lane, file) {
					found = append(found, Finding{File: file, How: o.Repo[name], SkippedLanes: []string{o.Lane}})
				}
				continue
			}
			found = append(found, a.check(o.Package, o.Test, file, o.Repo[name])...)
		}
	}
	return found
}

// Judge holds a recorded observation against the planner as it is now. The
// error says the run was not observed in full.
func (a *Auditor) Judge(o *Observation) ([]Finding, error) {
	return a.findings(o), o.incomplete()
}

func (a *Auditor) check(pkg, test, file, how string) []Finding {
	if lanes := a.declared.SkippedLanes(pkg, file); len(lanes) > 0 {
		return []Finding{{Package: pkg, Test: test, File: file, How: how, SkippedLanes: lanes}}
	}
	return nil
}

// changesSeen are the files a change to which the run could notice by
// touching name as how says: a tracked file it read or asked about, a file
// it looked for in vain, or a name added to a directory it listed.
func (a *Auditor) changesSeen(name, how string) []string {
	how, _, _ = strings.Cut(how, " ")
	switch {
	case a.tracked[name]:
		return []string{name}
	case strings.Contains(how, "l") && (name == "." || a.tracked[name+"/"]):
		entry := path.Join(name, newEntry)
		return []string{entry, entry + ".go"}
	case strings.Contains(how, "a") && !a.exists(name):
		return []string{name}
	}
	return nil
}

func (a *Auditor) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(a.root, filepath.FromSlash(name)))
	return err == nil
}

// compiledFindings holds the files the package's test binary is built from,
// with and without the race detector, against the planner.
func (a *Auditor) compiledFindings(ctx context.Context, dir string) ([]Finding, error) {
	var found []Finding
	for _, flags := range [][]string{nil, {"-race"}} {
		files, err := a.compiled(ctx, dir, flags...)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			for _, f := range a.check(dir, "", file, "compiled") {
				if !slices.ContainsFunc(found, func(known Finding) bool { return known.File == f.File }) {
					found = append(found, f)
				}
			}
		}
	}
	return found, nil
}

// compiled lists the repository files the test binary of the package in dir
// is built from under the go command's flags, with the names of files that
// would join them if someone added one to a directory it embeds.
func (a *Auditor) compiled(ctx context.Context, dir string, flags ...string) ([]string, error) {
	built := []string{"GoFiles", "CgoFiles", "CFiles", "HFiles", "SFiles", "EmbedFiles"}
	tested := []string{"TestGoFiles", "XTestGoFiles", "TestEmbedFiles", "XTestEmbedFiles"}
	// The patterns a package embeds are listed beside the files they match.
	patterns := map[string]string{"EmbedFiles": "EmbedPatterns", "TestEmbedFiles": "TestEmbedPatterns", "XTestEmbedFiles": "XTestEmbedPatterns"}
	fields := strings.Join(slices.Concat([]string{"Dir"}, built, tested, slices.Sorted(maps.Values(patterns))), ",")
	args := slices.Concat([]string{"list", "-deps", "-test", "-json=" + fields}, flags, []string{"."})
	out, err := output(ctx, filepath.Join(a.root, filepath.FromSlash(dir)), "go", args...)
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	packages := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg map[string]any
		if err := packages.Decode(&pkg); errors.Is(err, io.EOF) {
			return slices.Sorted(maps.Keys(files)), nil
		} else if err != nil {
			return nil, err
		}
		pkgDir, _ := pkg["Dir"].(string)
		if _, ok := within(pkgDir, []string{a.root}); !ok {
			continue
		}
		fields := built
		if pkgDir == filepath.Join(a.root, filepath.FromSlash(dir)) {
			// go list names a dependency's tests too; they are not compiled.
			fields = slices.Concat(built, tested)
		}
		for _, field := range fields {
			names := stringList(pkg[field])
			for _, file := range slices.Concat(names, newEmbeds(stringList(pkg[patterns[field]]), names)) {
				if rel, err := filepath.Rel(a.root, filepath.Join(pkgDir, file)); err == nil && !filepath.IsAbs(file) {
					files[filepath.ToSlash(rel)] = true
				}
			}
		}
	}
}

func stringList(value any) []string {
	items, _ := value.([]any)
	var list []string
	for _, item := range items {
		s, _ := item.(string)
		list = append(list, s)
	}
	return list
}

// newEmbeds are files not there yet, one beside each embedded file, that the
// patterns would embed. A pattern takes a file it matches and every file under
// a directory it matches, Go source included.
func newEmbeds(patterns, embedded []string) []string {
	added := map[string]bool{}
	for _, file := range embedded {
		for _, ext := range []string{"", ".go", path.Ext(file)} {
			entry := path.Join(path.Dir(file), newEntry+ext)
			for i, c := range entry + "/" {
				if c == '/' && slices.ContainsFunc(patterns, func(pattern string) bool {
					ok, _ := path.Match(strings.TrimPrefix(pattern, "all:"), entry[:i])
					return ok
				}) {
					added[entry] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(added))
}

// beforeTests names what a process touches when it runs no test.
const beforeTests = "TestMain or package initialization"

// maxRunArg bounds a -test.run pattern under Linux's 128 KiB limit on one
// argument.
const maxRunArg = 100 << 10

// nameTests fills in the test behind each finding of a whole-package run, by
// running halves of the package's tests until one is left. A file only a
// combination of tests touches keeps an empty name.
func (b *binary) nameTests(ctx context.Context, selected Selection, found []Finding) error {
	if len(found) == 0 {
		return nil
	}
	tests, err := b.tests(ctx, selected)
	if err != nil {
		return err
	}
	for i := range found {
		if found[i].Test, err = b.nameTest(ctx, tests, found[i].File); err != nil {
			return err
		}
	}
	return nil
}

func (b *binary) nameTest(ctx context.Context, tests []string, file string) (string, error) {
	touches := func(run string) (bool, error) {
		o, err := b.observe(ctx, "", Selection{Run: run})
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(b.auditor.findings(o), func(f Finding) bool { return f.File == file }), nil
	}
	if early, err := touches("^$"); err != nil || early {
		return beforeTests, err
	}
	for len(tests) > 1 {
		half := len(tests) / 2
		for len(anyOf(tests[:half])) > maxRunArg {
			half /= 2
		}
		hit, err := touches(anyOf(tests[:half]))
		if err != nil {
			return "", err
		}
		if hit {
			tests = tests[:half]
		} else {
			tests = tests[half:]
		}
	}
	if alone, err := touches(anyOf(tests)); err != nil || !alone {
		return "", err
	}
	return tests[0], nil
}

func anyOf(tests []string) string { return "^(" + strings.Join(tests, "|") + ")$" }
