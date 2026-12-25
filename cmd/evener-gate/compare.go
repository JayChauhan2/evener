package gate

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

var objectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// store is a git repository of its own that holds the commits other runs
// tested, without the contents of their files. It borrows the objects of the
// checkout, if there is one, whose own history and settings fetching into it
// leaves alone.
type store struct {
	dir string
	// fetching keeps two fetches from writing the store's settings at once.
	fetching *sync.Mutex
}

func openStore(repo, dir string) (store, error) {
	s := store{dir, &sync.Mutex{}}
	if _, err := git(dir, "init", "-q", "--bare"); err != nil {
		return s, err
	}
	origin := os.Getenv("GITHUB_SERVER_URL") + "/" + os.Getenv("GITHUB_REPOSITORY")
	if repo != "" {
		objects, err := git(repo, "rev-parse", "--path-format=absolute", "--git-path", "objects")
		if err != nil {
			return s, err
		}
		if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects), 0o644); err != nil {
			return s, err
		}
		if origin, err = git(repo, "remote", "get-url", "origin"); err != nil {
			return s, err
		}
	}
	_, err := git(dir, "remote", "add", "origin", strings.TrimSpace(origin))
	return s, err
}

// fetchedTree is the tree of a commit nobody checked out. The contents that
// the rules read and known does not cover are fetched together; git would
// fetch one that this forgot by itself.
func (s store) fetchedTree(commit string, known knownFacts) (*tree, error) {
	t, err := readGitTree(s.dir, commit)
	if err != nil {
		return nil, err
	}
	t.known = known
	var contents []string
	for _, name := range t.paths {
		file, ext := t.files[name], path.Ext(name)
		_, isKnownGo := known.Go[file.blob]
		_, isKnownTypeScript := known.TypeScript[file.blob]
		if ext == ".go" && !isKnownGo || slices.Contains(cilanes.TypeScriptSourceExts, ext) && !isKnownTypeScript ||
			ext == ".mod" || ext == ".work" || file.mode == linkMode || name == workflowFile {
			contents = append(contents, file.blob)
		}
	}
	_, err = s.fetch(contents)
	return t, err
}

// fetch gets the commits and returns those that GitHub says are gone. One that
// is gone fails the others with it, so they are then asked for in ever smaller
// parts. Nothing is offered in return: the branches of a shallow checkout would
// promise GitHub their whole history, and it would leave that out.
func (s store) fetch(commits []string) (gone []string, err error) {
	if len(commits) == 0 {
		return nil, nil
	}
	s.fetching.Lock()
	_, err = fed(s.dir, commits, "git", "-c", "fetch.negotiationAlgorithm=noop", "fetch", "-q", "--no-tags", "--no-write-fetch-head", "--depth=1", "--filter=blob:none", "origin", "--stdin")
	s.fetching.Unlock()
	if err == nil {
		return nil, nil
	}
	if !strings.Contains(err.Error(), "not our ref") {
		return nil, refuse(githubFailed, err)
	}
	if len(commits) == 1 {
		return commits, nil
	}
	half := len(commits) / 2
	gone, err = s.fetch(commits[:half])
	if err != nil {
		return nil, err
	}
	rest, err := s.fetch(commits[half:])
	return slices.Concat(gone, rest), err
}

// holding says for each commit, lane by lane, whether a result on it holds for
// tip. It leaves out the commits that are gone, and returns them.
func (s store) holding(a *analysis, tip string, commits []string) (holds map[string][]bool, gone []string, err error) {
	if gone, err = s.fetch(commits); err != nil {
		return nil, nil, err
	}
	differ, err := s.changes(tip, slices.DeleteFunc(slices.Clone(commits), func(commit string) bool { return slices.Contains(gone, commit) }))
	holds = map[string][]bool{}
	for commit, changes := range differ {
		holds[commit] = a.holds(changes)
	}
	return holds, gone, err
}

// change is a path at which another tree differs from this one, and the file's
// mode and content in each: only zeros where there is none.
type change struct{ path, here, there, blobHere, blobThere string }

// changes lists, for each commit, the paths at which it differs from tip.
func (s store) changes(tip string, commits []string) (map[string][]change, error) {
	pairs := make([]string, len(commits))
	found := make(map[string][]change, len(commits))
	for i, commit := range commits {
		// The second commit takes the place of the first one's parent, so
		// git prints the change from tip to commit.
		pairs[i] = commit + " " + tip
		found[commit] = nil
	}
	if len(commits) == 0 {
		return found, nil
	}
	out, err := fed(s.dir, pairs, "git", "diff-tree", "--stdin", "-r", "--no-renames", "--raw", "--no-abbrev", "-z")
	if err != nil {
		return nil, err
	}
	// "<commit>" opens each commit that differs at all, and every difference is
	// ":<mode> <mode> <id> <id> <status>" and then the path.
	commit := ""
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i < len(fields); i++ {
		if raw, ok := strings.CutPrefix(fields[i], ":"); ok && commit != "" && i+1 < len(fields) {
			modes := strings.Fields(raw)
			i++
			found[commit] = append(found[commit], change{fields[i], modes[0], modes[1], modes[2], modes[3]})
			continue
		}
		commit = fields[i]
		if _, asked := found[commit]; !asked && commit != "" {
			return nil, fmt.Errorf("git diff-tree printed %q", commit)
		}
	}
	return found, nil
}

// holds reports, for each lane of the catalog in order, whether a result from
// a tree with these differences holds for this one: whether no path that
// differs, added, changed or deleted, is one the lane reads. Without the tree's
// rules it holds only where nothing differs.
func (a *analysis) holds(changes []change) []bool {
	if a.ws == nil {
		return slices.Repeat([]bool{len(changes) == 0}, len(catalog))
	}
	lanes := make([]bool, len(catalog))
	for i := range lanes {
		lanes[i] = true
	}
	for _, c := range changes {
		reads := a.readersOf(c)
		for i := range lanes {
			lanes[i] = lanes[i] && !reads[i]
		}
	}
	return lanes
}

// readersOf are the lanes that read a path at which another tree differs. A
// link or a submodule is read by every lane in whichever tree it is.
func (a *analysis) readersOf(c change) []bool {
	if slices.ContainsFunc([]string{c.here, c.there}, func(mode string) bool { return mode == linkMode || mode == submoduleMode }) {
		return slices.Repeat([]bool{true}, len(catalog))
	}
	lanes, ok := a.readers[c.path]
	if !ok {
		lanes = a.ws.lanesReading(c.path)
		a.readers[c.path] = lanes
	}
	return lanes
}

// isOf reports whether the path is one of these or under one.
func (c change) isOf(paths []string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return cilanes.AtOrUnder(c.path, p) })
}

// asks matches what a script or a workflow can learn of the run, of the commit
// and its history, or from GitHub: whatever may differ where all files are the
// same.
var asks = regexp.MustCompile(`\bGITHUB_[A-Z_]+|\b(?:github|inputs|vars|secrets|needs)\.[\w.]+|\bgit\b|\bgh\b|\.git/`)

// asksMore names a file among the changes that asks for something more than the
// other tree's does, or "".
func (s store) asksMore(changes []change) (string, error) {
	var blobs []string
	for _, c := range changes {
		blobs = append(blobs, c.blobHere, c.blobThere)
	}
	slices.Sort(blobs)
	blobs = slices.DeleteFunc(slices.Compact(blobs), func(blob string) bool { return strings.Trim(blob, "0") == "" })
	if _, err := s.fetch(blobs); err != nil {
		return "", err
	}
	asked := map[string]map[string]int{}
	err := catBlobs(s.dir, blobs, func(blob string, data []byte) error {
		asked[blob] = map[string]int{}
		for _, m := range asks.FindAll(data, -1) {
			asked[blob][string(m)]++
		}
		return nil
	})
	for _, c := range changes {
		for what, times := range asked[c.blobHere] {
			if times > asked[c.blobThere][what] {
				return c.path, err
			}
		}
	}
	return "", err
}

// commitsOf are the commits the runs tested, those that are known.
func commitsOf(runs []observed) []string {
	var commits []string
	for _, o := range runs {
		if o.Commit != "" {
			commits = append(commits, o.Commit)
		}
	}
	slices.Sort(commits)
	return slices.Compact(commits)
}
