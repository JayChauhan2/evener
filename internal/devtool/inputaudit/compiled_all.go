package inputaudit

import "context"

// TEMPORARY exploration helpers; not committed.
func (a *Auditor) CompiledAll(ctx context.Context, dir string, race bool) ([]string, error) {
	if race {
		return a.compiled(ctx, dir, "-race")
	}
	return a.compiled(ctx, dir)
}
func (a *Auditor) Skipped(pkg, file string) []string { return a.declared.SkippedLanes(pkg, file) }
func (a *Auditor) Reaches(pkg, file string) bool     { return a.declared.Reaches(pkg, file) }
func (a *Auditor) Whole() []string                   { return a.declared.WholeTreeTesters() }
func (a *Auditor) Changes(name, how string) []string { return a.changesSeen(name, how) }
