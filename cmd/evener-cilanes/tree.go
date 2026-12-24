package cilanes

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// treeFile is one file of a git tree: its git mode and the id of its content.
type treeFile struct{ mode, blob string }

// tree is the content of one git tree. The rules read trees, never a
// checkout, so a merge candidate nobody has checked out is planned the same
// way as HEAD, and an uncommitted file cannot change an answer.
type tree struct {
	id    string
	files map[string]treeFile
	// paths are the files' slash-separated paths in byte order.
	paths []string
	// readBlobs calls each once for every blob id, in order.
	readBlobs func(ids []string, each func(id string, data []byte) error) error
}

func newTree(id string, files map[string]treeFile, readBlobs func([]string, func(string, []byte) error) error) *tree {
	return &tree{id: id, files: files, paths: slices.Sorted(maps.Keys(files)), readBlobs: readBlobs}
}

// readGitTree lists the tree of rev, a commit or a tree, in repo.
func readGitTree(repo, rev string) (*tree, error) {
	id, err := git(repo, "rev-parse", "--verify", "--end-of-options", rev+"^{tree}")
	if err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	entries, err := gitPaths(repo, "ls-tree", "-r", "-z", "--full-tree", id)
	if err != nil {
		return nil, err
	}
	files := make(map[string]treeFile, len(entries))
	for _, entry := range entries {
		// Each entry is "<mode> <type> <id>\t<path>".
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree printed %q", entry)
		}
		files[name] = treeFile{mode: fields[0], blob: fields[2]}
	}
	return newTree(id, files, func(ids []string, each func(string, []byte) error) error {
		return catBlobs(repo, ids, each)
	}), nil
}

// catBlobs streams blobs through one git cat-file process.
func catBlobs(repo string, ids []string, each func(id string, data []byte) error) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir = repo
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := func() error {
		out := bufio.NewReaderSize(stdout, 1<<20)
		for _, id := range ids {
			// "<id> blob <size>\n<content>\n", or "<id> missing\n".
			header, err := out.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			fields := strings.Fields(header)
			if len(fields) != 3 || fields[0] != id || fields[1] != "blob" {
				return fmt.Errorf("git cat-file printed %q for blob %s", strings.TrimSpace(header), id)
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil {
				return err
			}
			data := make([]byte, size+1)
			if _, err := io.ReadFull(out, data); err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			if err := each(id, data[:size]); err != nil {
				return err
			}
		}
		return nil
	}()
	if readErr != nil {
		cancel()
		_ = cmd.Wait()
		return readErr
	}
	return cmd.Wait()
}

// readFile returns one file's content.
func (t *tree) readFile(name string) ([]byte, error) {
	file, ok := t.files[name]
	if !ok {
		return nil, fmt.Errorf("%s: no such file in tree %s", name, t.id)
	}
	var content []byte
	err := t.readBlobs([]string{file.blob}, func(_ string, data []byte) error {
		content = data
		return nil
	})
	return content, err
}

// sourceFacts is what the rules read from one source file. It depends on the
// file's content and language alone, never on where the file sits, so a blob
// read once is never read again.
type sourceFacts struct {
	Imports []string
	// Names are the strings that could name a path.
	Names []string
	// Walks reports a call that walks a directory tree.
	Walks bool
	// ListsFiles and AsksTopLevel report strings that ask git for the
	// tracked files and for the root of the checkout.
	ListsFiles, AsksTopLevel bool
}

// factCache holds the facts of every source blob read so far, by language
// and blob id.
type factCache struct {
	facts map[string]sourceFacts
	// used are the entries the trees loaded through this cache need, the
	// only ones save keeps.
	used map[string]bool
}

func newFactCache() *factCache {
	return &factCache{facts: map[string]sourceFacts{}, used: map[string]bool{}}
}

// A sourceLanguage reads one kind of source file.
type sourceLanguage struct {
	name string
	read func(data []byte) (sourceFacts, error)
}

func (l sourceLanguage) key(blob string) string { return l.name + ":" + blob }

// load reads the facts of the named files that the cache lacks, parsing on
// every core.
func (c *factCache) load(t *tree, language sourceLanguage, names []string) error {
	var missing []string
	nameOf := map[string]string{}
	for _, name := range names {
		blob := t.files[name].blob
		key := language.key(blob)
		c.used[key] = true
		if _, ok := c.facts[key]; ok || nameOf[blob] != "" {
			continue
		}
		nameOf[blob] = name
		missing = append(missing, blob)
	}
	type source struct {
		blob string
		data []byte
	}
	sources := make(chan source)
	var mu sync.Mutex
	var errs []error
	var workers sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		workers.Go(func() {
			for s := range sources {
				facts, err := language.read(s.data)
				mu.Lock()
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", nameOf[s.blob], err))
				} else {
					c.facts[language.key(s.blob)] = facts
				}
				mu.Unlock()
			}
		})
	}
	err := t.readBlobs(missing, func(blob string, data []byte) error {
		sources <- source{blob, data}
		return nil
	})
	close(sources)
	workers.Wait()
	return errors.Join(append(errs, err)...)
}

func (c *factCache) of(t *tree, language sourceLanguage, name string) sourceFacts {
	return c.facts[language.key(t.files[name].blob)]
}

// openFactCache reads a cache file. The cache is only a shortcut, so a file
// that is missing, damaged, or written by another version of the engine is an
// empty cache.
func openFactCache(file string) *factCache {
	c := newFactCache()
	if file == "" {
		return c
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return c
	}
	header := cacheHeader(data[min(len(data), cacheHeaderSize):])
	if !bytes.HasPrefix(data, header) {
		return c
	}
	var facts map[string]sourceFacts
	if err := gob.NewDecoder(bytes.NewReader(data[cacheHeaderSize:])).Decode(&facts); err != nil {
		return c
	}
	c.facts = facts
	return c
}

// save writes the entries this process used, so blobs no tree has any more
// fall out of the cache.
func (c *factCache) save(file string) error {
	if file == "" {
		return nil
	}
	kept := maps.Clone(c.facts)
	maps.DeleteFunc(kept, func(key string, _ sourceFacts) bool { return !c.used[key] })
	var body bytes.Buffer
	if err := gob.NewEncoder(&body).Encode(kept); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, append(cacheHeader(body.Bytes()), body.Bytes()...), 0o644)
}

const cacheHeaderSize = 4 * sha256.Size // two digests in hex

// cacheHeader names the engine that wrote a cache and its body's digest.
func cacheHeader(body []byte) []byte {
	return []byte(engineVersion() + digest(body))
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

//go:embed *.go
var engineSource embed.FS

// engineVersion is a digest of this package's own source. Every key and
// cache carries it, so no answer outlives the rules that gave it and nobody
// has to remember to raise a version number.
var engineVersion = sync.OnceValue(func() string {
	files, err := engineSource.ReadDir(".")
	if err != nil {
		panic(err)
	}
	h := sha256.New()
	for _, file := range files {
		data, err := engineSource.ReadFile(file.Name())
		if err != nil {
			panic(err)
		}
		_, _ = fmt.Fprintf(h, "%s %s\n", digest(data), file.Name())
	}
	return hex.EncodeToString(h.Sum(nil))
})
