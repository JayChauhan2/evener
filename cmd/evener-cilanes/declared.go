package cilanes

import "slices"

// Declared answers, for one tree, which lanes read a file.
var (
	exploreLast   string
	exploreTested = map[string]map[string]bool{}
)

type Declared struct{ ws, byName *workspace }

func LoadDeclared(repo string) (*Declared, error) {
	t, err := readGitTree(repo, "HEAD")
	if err != nil {
		return nil, err
	}
	ws, err := loadWorkspace(t, newFactCache())
	if err != nil {
		return nil, err
	}
	byName, err := loadWorkspace(t, newFactCache())
	if err != nil {
		return nil, err
	}
	byName.wholeTreeTesters = nil
	return &Declared{ws: ws, byName: byName}, nil
}

func (d *Declared) SkippedLanes(pkgDir, file string) []string {
	reads := d.ws.lanesReading(file)
	var skipped []string
	for i, l := range catalog {
		if l.runsPackage != nil && l.runsPackage(pkgDir, d.ws.moduleOf(pkgDir)) && !reads[i] {
			skipped = append(skipped, l.id())
		}
	}
	return skipped
}

// Reaches: whether file reaches the package with the whole-tree rule off and
// the lanes ignored: exploration only.
func (d *Declared) Reaches(pkgDir, file string) bool {
	d.byName.lanesReading(file)
	return exploreLast == "every" || exploreTested[exploreLast][pkgDir]
}

func (d *Declared) WholeTreeTesters() []string {
	var out []string
	for dir := range d.ws.wholeTreeTesters {
		out = append(out, dir)
	}
	slices.Sort(out)
	return out
}

func (d *Declared) HasLane(name string) bool {
	return slices.ContainsFunc(catalog, func(l lane) bool { return l.id() == name })
}

func (d *Declared) Skips(name, file string) bool {
	return !d.ws.lanesReading(file)[slices.IndexFunc(catalog, func(l lane) bool { return l.id() == name })]
}
