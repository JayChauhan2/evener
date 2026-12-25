package gate

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// asks matches what a script or a workflow can learn of the run, of the commit
// and its history, or from GitHub: whatever may differ where all files are the
// same.
var asks = regexp.MustCompile(`\bGITHUB_[A-Z_]+|\b(?:github|inputs|vars|secrets|needs|steps)\.[\w.]+|\bgit\b|\bgh\b|\.git/`)

// asksMore names a file among the changes with a question that the other tree's
// does not ask, or "".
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
	content := map[string][]byte{}
	if err := catBlobs(s.dir, blobs, func(blob string, data []byte) error {
		content[blob] = slices.Clone(data)
		return nil
	}); err != nil {
		return "", err
	}
	for _, c := range changes {
		here, err := questions(c.path, content[c.blobHere])
		if err != nil {
			return "", err
		}
		there, err := questions(c.path, content[c.blobThere])
		if err != nil {
			return "", err
		}
		for question, times := range here {
			if times > there[question] {
				return c.path, nil
			}
		}
	}
	return "", nil
}

// questions counts the parts of a file that ask: the lines of a script, and of
// a workflow or an action its steps and each job without them. A step is one
// part, so that a condition cannot move to another step unseen.
func questions(file string, data []byte) (map[string]int, error) {
	parts := strings.Split(string(data), "\n")
	if ext := path.Ext(file); strings.HasPrefix(file, ".github/") && (ext == ".yml" || ext == ".yaml") {
		var whole map[string]any
		if err := yaml.Unmarshal(data, &whole); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		parts = yamlParts("", whole)
	}
	asked := map[string]int{}
	for _, part := range parts {
		if asks.MatchString(part) {
			asked[strings.TrimSpace(part)]++
		}
	}
	return asked, nil
}

func yamlParts(name string, node map[string]any) []string {
	var parts []string
	rest := maps.Clone(node)
	if jobs, ok := node["jobs"].(map[string]any); ok {
		delete(rest, "jobs")
		for id, job := range jobs {
			if job, ok := job.(map[string]any); ok {
				parts = append(parts, yamlParts(id, job)...)
			}
		}
	}
	if runs, ok := node["runs"].(map[string]any); ok {
		delete(rest, "runs")
		parts = append(parts, yamlParts("runs", runs)...)
	}
	if steps, ok := node["steps"].([]any); ok {
		delete(rest, "steps")
		for _, step := range steps {
			parts = append(parts, fmt.Sprintf("%s: %v", name, step))
		}
	}
	return append(parts, fmt.Sprintf("%s: %v", name, rest))
}
