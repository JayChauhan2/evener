package cilanes

import (
	"slices"
	"strings"
)

// Declared answers, for one checkout, which lanes a change to one file runs.
// The input audit (internal/devtool/inputaudit) holds it against the files
// tests are seen to touch: a file a test reads and that would skip one of the
// test's lanes is an input the planner missed.
type Declared struct {
	ws    *workspace
	plans map[string]plan
}

// LoadDeclared reads the checkout at repo.
func LoadDeclared(repo string) (*Declared, error) {
	tracked, err := gitPaths(repo, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	ws, err := loadWorkspace(repo, tracked)
	if err != nil {
		return nil, err
	}
	return &Declared{ws: ws, plans: map[string]plan{}}, nil
}

// HasLane reports whether the planner knows a lane by that name.
func (d *Declared) HasLane(name string) bool {
	return slices.ContainsFunc(catalog, func(l lane) bool { return l.id() == name })
}

// Skips reports whether a change to file alone would skip the lane.
func (d *Declared) Skips(lane, file string) bool {
	return !d.plan(file).runs(lane)
}

// SkippedLanes are the lanes that run the tests of the package in pkgDir and
// that a change to file alone would skip.
func (d *Declared) SkippedLanes(pkgDir, file string) []string {
	p := d.plan(file)
	var skipped []string
	for _, l := range catalog {
		if l.runsPackage != nil && l.runsPackage(pkgDir, d.ws.moduleOf(pkgDir)) && !p.runs(l.id()) {
			skipped = append(skipped, l.id())
		}
	}
	return skipped
}

// plan plans a change to file alone. A package's sources share one plan, and
// so do its tests, unless something but their package tells them apart.
func (d *Declared) plan(file string) plan {
	if p, ok := d.plans[file]; ok {
		return p
	}
	class := file
	if dir, ok := d.ws.packageSource(file); ok && !d.namedAlone(file) {
		class = dir + "/*.go"
		if strings.HasSuffix(file, "_test.go") {
			class = dir + "/*_test.go"
		}
	}
	p, ok := d.plans[class]
	if !ok {
		p = planLanes(d.ws, []string{file})
		d.plans[class] = p
	}
	d.plans[file] = p
	return p
}

// namedAlone reports whether the planner has a rule for the Go file itself,
// so its plan may differ from its package's other files.
func (d *Declared) namedAlone(file string) bool {
	if steersEveryLane(file) || typeScriptTreeOf(file) != "" || d.ws.goReadByTypeScript[file] {
		return true
	}
	build, test := d.ws.readersOf(file)
	return len(build)+len(test) > 0
}
