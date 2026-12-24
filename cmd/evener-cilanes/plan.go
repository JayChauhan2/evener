package cilanes

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
)

// plan is the set of lanes a change runs. A lane runs unless the plan can
// show that nothing it builds or tests depends on the change.
type plan struct {
	// why maps each lane that runs to a changed path that runs it.
	why map[string]string
}

func (p plan) runs(id string) bool {
	_, ok := p.why[id]
	return ok
}

// markWhere runs every lane that matches, crediting why.
func (p plan) markWhere(matches func(lane) bool, why string) {
	for _, l := range catalog {
		if matches(l) {
			setIfAbsent(p.why, l.id(), why)
		}
	}
}

func everyLane(lane) bool { return true }

// setIfAbsent keeps the first reason recorded for a key.
func setIfAbsent(m map[string]string, key, value string) {
	if _, ok := m[key]; !ok {
		m[key] = value
	}
}

// runsEverything reports the first changed path that runs every lane
// without consulting the workspace, so the caller can skip loading it: a
// path that steers every lane, or no changed path at all.
func runsEverything(changed []string) (string, bool) {
	if len(changed) == 0 {
		return "(no changed paths)", true
	}
	if i := slices.IndexFunc(changed, steersEveryLane); i >= 0 {
		return changed[i], true
	}
	return "", false
}

func allLanes(why string) plan {
	p := plan{why: map[string]string{}}
	p.markWhere(everyLane, why)
	return p
}

// planLanes decides which lanes a change to the changed paths runs: every
// lane whose result can depend on one of them.
func planLanes(ws *workspace, changed []string) plan {
	if why, ok := runsEverything(changed); ok {
		return allLanes(why)
	}
	p := plan{why: map[string]string{}}
	for _, file := range changed {
		readers := ws.lanesReading(file)
		for i, l := range catalog {
			if readers[i] {
				setIfAbsent(p.why, l.id(), file)
			}
		}
	}
	return p
}

// lanesReading reports, for each lane of the catalog in order, whether the
// lane's result can depend on file. This one rule decides both what a change
// runs and what a lane's key covers (keys.go), so a lane a change must run
// always has a new key.
//
// A path that steers every lane, that a symbolic link leads to, or that no
// rule below places, is read by every lane. The rest are placed by what they
// are:
//
//   - A workspace package's Go source is read by the Go source lanes, and by
//     every lane that runs or builds a package depending on it.
//   - A path in a TypeScript tree is read by the TypeScript lanes.
//   - A path in a TypeScript tree or a read tree is read by every lane that
//     runs or builds a package whose source names it, or a directory in the
//     tree holding it, with that package's own dependents.
//   - A path TypeScript source names, or one in a directory it names, is read
//     by the TypeScript lanes.
//
// A whole-tree lane, and a lane that runs a package whose tests read the
// whole repository, reads every file.
func (ws *workspace) lanesReading(file string) []bool {
	tree := treeOf(file)
	pkgDir, isPackageSource := ws.packageSource(file)
	if steersEveryLane(file) || ws.isLinked(file) || (strings.HasSuffix(file, ".go") && !isPackageSource) || (tree == "" && !isPackageSource) {
		return ws.lanesWhere("every", everyLane, nil, nil)
	}
	typeScript := typeScriptTreeOf(file) != ""
	for p := file; !typeScript && p != "."; p = path.Dir(p) {
		typeScript = ws.namedByTypeScript[p]
	}
	var buildSeeds, testSeeds []string
	switch {
	case !isPackageSource:
	case strings.HasSuffix(file, "_test.go"):
		testSeeds = append(testSeeds, pkgDir)
	default:
		buildSeeds = append(buildSeeds, pkgDir)
	}
	for p := file; tree != "" && atOrUnder(p, tree); p = path.Dir(p) {
		buildSeeds = append(buildSeeds, ws.builders.byPath[p]...)
		testSeeds = append(testSeeds, ws.testers.byPath[p]...)
	}
	// Files with the same seeds have the same readers, and most of a
	// package's files do.
	class := fmt.Sprint(isPackageSource, typeScript, buildSeeds, testSeeds)
	return ws.lanesWhere(class, func(l lane) bool {
		return l.wholeTree || (l.goSource && isPackageSource) || (l.typeScript && typeScript)
	}, buildSeeds, testSeeds)
}

// lanesWhere reports which lanes match, or run or build a package that a
// change to the seeds reaches. class names the answer, which is worked out once.
func (ws *workspace) lanesWhere(class string, matches func(lane) bool, buildSeeds, testSeeds []string) []bool {
	exploreLast = class
	if lanes, ok := ws.lanesOf[class]; ok {
		return lanes
	}
	built, tested := ws.affected(buildSeeds, slices.Concat(testSeeds, slices.Collect(maps.Keys(ws.wholeTreeTesters))))
	if ws.wholeTreeTesters == nil {
		exploreTested[class] = tested
	}
	lanes := make([]bool, len(catalog))
	for i, l := range catalog {
		lanes[i] = matches(l) || slices.ContainsFunc(l.builds, func(dir string) bool { return built[dir] })
		for dir := range tested {
			lanes[i] = lanes[i] || l.runsPackage != nil && l.runsPackage(dir, ws.moduleOf(dir))
		}
	}
	ws.lanesOf[class] = lanes
	return lanes
}

func steersEveryLane(file string) bool {
	if slices.Contains(everyLaneBaseNames, path.Base(file)) {
		return true
	}
	return slices.ContainsFunc(everyLanePaths, func(p string) bool { return atOrUnder(file, p) })
}

func typeScriptTreeOf(file string) string { return holding(typeScriptTrees, file) }

// treeOf is the TypeScript or read tree holding file, or "". A document at the
// repository root is a tree of its own.
func treeOf(file string) string {
	if path.Dir(file) == "." && path.Ext(file) == ".md" {
		return file
	}
	return cmp.Or(typeScriptTreeOf(file), holding(readTrees, file))
}

func holding(trees []string, file string) string {
	if i := slices.IndexFunc(trees, func(tree string) bool { return atOrUnder(file, tree) }); i >= 0 {
		return trees[i]
	}
	return ""
}

// writeOutputs writes the plan as GitHub step outputs. skip lists the jobs
// none of whose lanes run; a job that runs some of its matrix cells is not
// in skip, and its exclude_<job> output lists the cells it skips, as
// matrix.exclude entries.
func (p plan) writeOutputs(w io.Writer) error {
	skip := []string{}
	cellsRun := map[string]int{}
	excluded := map[string][]map[string]string{}
	for _, l := range catalog {
		if p.runs(l.id()) {
			cellsRun[l.job]++
		} else if l.cell != "" {
			excluded[l.job] = append(excluded[l.job], map[string]string{matrixKeys[l.job]: l.cell})
		}
	}
	for _, l := range catalog {
		if cellsRun[l.job] == 0 && !slices.Contains(skip, l.job) {
			skip = append(skip, l.job)
		}
	}
	// json.Marshal cannot fail on string slices and string maps.
	var out strings.Builder
	line := func(name string, value any) {
		data, _ := json.Marshal(value)
		out.WriteString(name + "=" + string(data) + "\n")
	}
	line("skip", skip)
	for _, job := range slices.Sorted(maps.Keys(matrixKeys)) {
		cells := excluded[job]
		if cellsRun[job] == 0 || cells == nil {
			cells = []map[string]string{}
		}
		line("exclude_"+strings.ReplaceAll(job, "-", "_"), cells)
	}
	_, err := io.WriteString(w, out.String())
	return err
}

// writeReport lists each lane with its verdict and, for a lane that runs,
// the changed path that runs it.
func (p plan) writeReport(w io.Writer) error {
	for _, l := range catalog {
		verdict := "skip"
		if p.runs(l.id()) {
			verdict = "run "
		}
		if _, err := fmt.Fprintf(w, "%s %-28s %s\n", verdict, l.id(), p.why[l.id()]); err != nil {
			return err
		}
	}
	return nil
}
