// Package filetrace runs a command under strace and says which files it and
// everything it starts touched, and which program touched each. It needs
// Linux and strace.
package filetrace

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Touch says how a traced command touched one path.
type Touch uint8

const (
	// Read is a path opened for reading, executed, or a link followed.
	Read Touch = 1 << iota
	// Listed is a directory whose entries were read.
	Listed
	// Asked is a path whose existence, type, size or time was asked for.
	Asked
	// Absent is a path looked for and not there.
	Absent
	// Written is a path the command created, changed or removed. What it reads
	// back afterwards is its own output, so no other touch follows it.
	Written
)

// Trace is what one command touched, across every process it started, which is
// what a test that shells out to git, bash or the go command needs. Paths are
// absolute. It cannot show the clock, which programs read without a system
// call, or an environment variable, which no system call reports.
type Trace struct {
	// Touched holds, for each path, every program that touched it and how. A
	// program another one started is named with it, as in "git status<go build"
	// for the git a build starts.
	Touched map[string]map[string]Touch
	// Tests are the directories Go test binaries were started in, with the
	// binaries and their flags. The go command starts one in the directory of its
	// package.
	Tests map[string][]string
	// Unplaced are relative paths whose working directory was unknown.
	Unplaced []string
	// Failed is how the command ended, when it was not with success.
	Failed string
}

// syscalls are the calls traced: every call that takes a path, process
// creation and directory listing.
const syscalls = "trace=%file,%process,getdents64,fchdir"

// signals leaves out the two that fill a trace. strace says nothing of the end
// of a process killed by a signal it was not asked to show.
const signals = "signal=!urg,chld"

// settle is how long what a command left running has to end by itself. The
// command's result is fixed by then, so nothing seen later could bear on it.
const settle = time.Second

// Run runs cmd, whose Dir is set, under strace until it ends, and reduces what
// it and its children did. The error is the tracer's; how the command ended is
// in the trace.
func Run(cmd *exec.Cmd) (*Trace, error) {
	strace, err := exec.LookPath("strace")
	if err != nil {
		return nil, fmt.Errorf("tracing needs strace: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	// strace opens the pipe through this process's descriptor table, so the
	// traced command never inherits it.
	args := []string{
		"strace", "-f", "--quiet=attach,personality", "--decode-pids=pidns", "--interruptible=waiting", "--seccomp-bpf", "-y", "-x", "-s", "128", "-e", syscalls, "-e", signals,
		"-o", fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), w.Fd()), "--", cmd.Path,
	}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = strace
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		return nil, err
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = w.Close()
		exited <- err
	}()
	seen, ended, err := parse(r, cmd.Dir, func() {
		// strace follows every process to its end, and a daemon has none. It
		// kills what it still traces when it is told to stop.
		time.AfterFunc(settle, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })
	})
	if exit := <-exited; err == nil && !ended {
		err = fmt.Errorf("the trace ended before the command: %w", exit)
	}
	return seen, err
}

// process is the state a thread shares with its process: the working
// directory, the program it runs, and that program's name in Trace.Touched.
type process struct {
	cwd, program, name string
}

type reducer struct {
	trace *Trace
	procs map[int]*process
	// pending holds each thread's call that has started and not returned.
	pending map[int]string
	// waiting holds the lines of each thread whose creation has not returned:
	// until it does, nothing says whose directory and name it began with.
	waiting  map[int][]string
	written  map[string]bool
	unplaced map[string]bool
	first    *process
	root     int
	ended    func()
}

// parse reduces strace -f -y output. dir is the traced command's directory,
// and ended is called when the command itself has exited, which whole reports.
func parse(r io.Reader, dir string, ended func()) (seen *Trace, whole bool, err error) {
	s := &reducer{
		trace: &Trace{Touched: map[string]map[string]Touch{}, Tests: map[string][]string{}},
		procs: map[int]*process{}, pending: map[int]string{}, waiting: map[int][]string{}, written: map[string]bool{}, unplaced: map[string]bool{},
		first: &process{cwd: dir},
		ended: func() { whole = true; ended() },
	}
	in := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := in.ReadString('\n')
		if line != "" {
			s.line(strings.TrimSuffix(line, "\n"))
		}
		if err != nil {
			s.release()
			s.trace.Unplaced = slices.Sorted(maps.Keys(s.unplaced))
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return s.trace, whole, err
		}
	}
}

const unfinished = " <unfinished ...>"

var (
	pidChanged = regexp.MustCompile(` ?<pid changed to (\d+) \.\.\.>$`)
	resumed    = regexp.MustCompile(`^<\.\.\. \w+ resumed>`)
)

func (s *reducer) line(line string) {
	pidText, rest, ok := strings.Cut(line, " ")
	pid, err := strconv.Atoi(pidText)
	if !ok || err != nil {
		return
	}
	if s.root == 0 {
		s.root, s.procs[pid] = pid, s.first
	}
	s.event(pid, strings.TrimLeft(rest, " "))
}

// create gives a thread its state, and catches up on what it has done.
func (s *reducer) create(pid int, p *process) {
	s.procs[pid] = p
	did := s.waiting[pid]
	delete(s.waiting, pid)
	for _, rest := range did {
		s.event(pid, rest)
	}
}

// release reads what is still waiting when the trace ends: whoever created
// those threads was killed first.
func (s *reducer) release() {
	for len(s.waiting) > 0 {
		s.create(slices.Min(slices.Collect(maps.Keys(s.waiting))), &process{})
	}
}

// event is one line about a thread.
func (s *reducer) event(pid int, rest string) {
	p := s.procs[pid]
	switch {
	case p == nil:
		s.waiting[pid] = append(s.waiting[pid], rest)
		return
	case strings.HasPrefix(rest, "---"):
		return
	case strings.HasPrefix(rest, "+++ superseded"):
		// Another thread executed a program and took this one's id.
		return
	case strings.HasPrefix(rest, "+++ "):
		delete(s.procs, pid)
		delete(s.pending, pid)
		if pid == s.root {
			if exit := strings.Trim(rest, "+ "); exit != "exited with 0" {
				s.trace.Failed = exit
			}
			// A later process can be given the same id.
			s.root = -1
			s.ended()
		}
		return
	}
	if started, ok := strings.CutSuffix(rest, unfinished); ok {
		s.pending[pid] = started
		return
	}
	if m := pidChanged.FindStringSubmatchIndex(rest); m != nil {
		// A thread that executes a program takes its process's id.
		leader, _ := strconv.Atoi(rest[m[2]:m[3]])
		s.procs[leader] = p
		s.pending[leader] = rest[:m[0]]
		return
	}
	if loc := resumed.FindStringIndex(rest); loc != nil {
		started, ok := s.pending[pid]
		if !ok {
			return
		}
		delete(s.pending, pid)
		rest = started + rest[loc[1]:]
	}
	if c, ok := parseCall(rest); ok {
		s.apply(p, c)
	}
}

func isClone(call string) bool {
	return strings.HasPrefix(call, "clone") || strings.HasPrefix(call, "fork") || strings.HasPrefix(call, "vfork")
}

// call is one finished system call.
type call struct {
	name   string
	args   []string
	result string
}

// parseCall splits "name(arg, arg) = result". Arguments split at commas
// outside strings, brackets and the <path> strace prints after a descriptor.
func parseCall(text string) (call, bool) {
	open := strings.IndexByte(text, '(')
	if open <= 0 {
		return call{}, false
	}
	c := call{name: text[:open]}
	depth, start := 0, open+1
	for i := open + 1; i < len(text); i++ {
		switch text[i] {
		case '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case '<':
			// "3</path>" or "AT_FDCWD</path>"; "<<" is a shift in a flag set.
			if end := strings.IndexByte(text[i:], '>'); end > 0 && i > 0 && text[i-1] != ' ' && text[i-1] != '<' && text[i+1] != '<' {
				i += end
			}
		case '(', '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				c.args = append(c.args, strings.TrimSpace(text[start:i]))
				start = i + 1
			}
		case ')':
			if depth > 0 {
				depth--
				continue
			}
			if last := strings.TrimSpace(text[start:i]); last != "" || len(c.args) > 0 {
				c.args = append(c.args, last)
			}
			result, ok := strings.CutPrefix(strings.TrimLeft(text[i+1:], " "), "= ")
			c.result = result
			return c, ok
		}
	}
	return call{}, false
}

// pathArgs are the positions of each call's path arguments, as pairs of the
// directory descriptor's position (-1 when the call takes none) and the
// path's.
var pathArgs = map[string][][2]int{
	"open": {{-1, 0}}, "openat": {{0, 1}}, "openat2": {{0, 1}}, "creat": {{-1, 0}},
	"execve": {{-1, 0}}, "execveat": {{0, 1}},
	"readlink": {{-1, 0}}, "readlinkat": {{0, 1}},
	"stat": {{-1, 0}}, "lstat": {{-1, 0}}, "newfstatat": {{0, 1}}, "statx": {{0, 1}}, "statfs": {{-1, 0}},
	"access": {{-1, 0}}, "faccessat": {{0, 1}}, "faccessat2": {{0, 1}},
	"getxattr": {{-1, 0}}, "lgetxattr": {{-1, 0}}, "listxattr": {{-1, 0}}, "llistxattr": {{-1, 0}},
	"inotify_add_watch": {{-1, 1}},
	"chdir":             {{-1, 0}},
	"mkdir":             {{-1, 0}}, "mkdirat": {{0, 1}}, "mknod": {{-1, 0}}, "mknodat": {{0, 1}},
	"rmdir": {{-1, 0}}, "unlink": {{-1, 0}}, "unlinkat": {{0, 1}},
	"rename": {{-1, 0}, {-1, 1}}, "renameat": {{0, 1}, {2, 3}}, "renameat2": {{0, 1}, {2, 3}},
	"link": {{-1, 0}, {-1, 1}}, "linkat": {{0, 1}, {2, 3}},
	"symlink": {{-1, 1}}, "symlinkat": {{1, 2}},
	"chmod": {{-1, 0}}, "fchmodat": {{0, 1}}, "fchmodat2": {{0, 1}},
	"chown": {{-1, 0}}, "lchown": {{-1, 0}}, "fchownat": {{0, 1}},
	"utime": {{-1, 0}}, "utimes": {{-1, 0}}, "utimensat": {{0, 1}}, "truncate": {{-1, 0}},
}

var (
	readCalls = map[string]bool{"open": true, "openat": true, "openat2": true, "execve": true, "execveat": true, "readlink": true, "readlinkat": true}
	statCalls = map[string]bool{
		"stat": true, "lstat": true, "newfstatat": true, "statx": true, "statfs": true, "access": true, "faccessat": true, "faccessat2": true,
		"getxattr": true, "lgetxattr": true, "listxattr": true, "llistxattr": true, "inotify_add_watch": true, "chdir": true,
	}
	// ownNumber is the number that strace knows a process by whose creator, in a
	// namespace of its own, was told another.
	ownNumber = regexp.MustCompile(`/\* (\d+) in strace's PID NS \*/`)
	cloneFlag = regexp.MustCompile(`flags=([A-Z_|]+)`)
	execArg   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
)

func (s *reducer) apply(p *process, c call) {
	switch {
	case isClone(c.name):
		number := c.result
		if m := ownNumber.FindStringSubmatch(number); m != nil {
			number = m[1]
		}
		child, err := strconv.Atoi(number)
		if err != nil {
			return
		}
		flags := ""
		if m := cloneFlag.FindStringSubmatch(strings.Join(c.args, " ")); m != nil {
			flags = m[1]
		}
		if strings.Contains(flags, "CLONE_THREAD") {
			s.create(child, p)
		} else {
			copied := *p
			s.create(child, &copied)
		}
		return
	case len(c.args) == 0:
		return
	case c.name == "getdents64":
		if dir, ok := descriptorPath(c.args[0]); ok {
			s.touch(p, dir, Listed)
		}
		return
	case c.name == "fchdir":
		if dir, ok := descriptorPath(c.args[0]); ok && c.result == "0" {
			p.cwd = dir
		}
		return
	}
	for _, position := range pathArgs[c.name] {
		if len(c.args) <= position[1] {
			continue
		}
		// strace knows where a process runs that has changed its root, or that
		// nothing says who created.
		if at := position[0]; at >= 0 && strings.HasPrefix(c.args[at], "AT_FDCWD<") {
			p.cwd, _ = descriptorPath(c.args[at])
		}
		if name, ok := s.resolve(p, c, position); ok {
			s.access(p, c, name)
		}
	}
}

// resolve is the absolute path of one path argument.
func (s *reducer) resolve(p *process, c call, position [2]int) (string, bool) {
	name, ok := quoted(c.args[position[1]])
	if !ok {
		return "", false
	}
	base := p.cwd
	if position[0] >= 0 {
		base, ok = descriptorPath(c.args[position[0]])
	}
	if path.IsAbs(name) {
		return path.Clean(name), true
	}
	if !ok {
		return "", false
	}
	if base == "" {
		s.unplaced[name] = true
		return "", false
	}
	return path.Join(base, name), true
}

func (s *reducer) access(p *process, c call, name string) {
	failed := strings.HasPrefix(c.result, "-1 ")
	missing := strings.HasPrefix(c.result, "-1 ENOENT") || strings.HasPrefix(c.result, "-1 ENOTDIR")
	switch {
	case (readCalls[c.name] || statCalls[c.name]) && missing:
		s.touch(p, name, Absent)
	case statCalls[c.name]:
		s.touch(p, name, Asked)
		if c.name == "chdir" && !failed {
			p.cwd = name
		}
	case strings.HasPrefix(c.name, "exec"):
		if failed {
			s.touch(p, name, Asked)
			return
		}
		startedBy := p.program
		p.program = programName(name, c.args)
		p.name = p.program
		if startedBy != "" {
			p.name += "<" + startedBy
		}
		if strings.HasSuffix(name, ".test") {
			s.trace.Tests[p.cwd] = append(append(s.trace.Tests[p.cwd], name), arguments(c.args)...)
		}
		s.touch(p, name, Read)
	case strings.HasPrefix(c.name, "open"):
		how := openKind(strings.Join(c.args[1:], ","))
		if failed && how&Written == 0 {
			how = Asked
		}
		// The descriptor names the file a symbolic link led to.
		if target, ok := descriptorPath(c.result); ok && target != name {
			s.touch(p, target, how)
		}
		s.touch(p, name, how)
	case readCalls[c.name]:
		s.touch(p, name, Read)
	case !failed:
		s.touch(p, name, Written)
	}
}

// arguments are the arguments of an exec call, without the program's name.
func arguments(args []string) []string {
	if len(args) < 2 {
		return nil
	}
	var words []string
	for _, word := range execArg.FindAllString(args[1], -1) {
		word, _ = quoted(word)
		words = append(words, word)
	}
	return words[min(1, len(words)):]
}

// programName is the program an exec call starts, with the command for git, go
// and evener-dev, whose commands depend on different files. A go list that says
// what tests import is a command of its own. evener-dev goes by that name
// whatever its binary is called.
func programName(file string, args []string) string {
	name, words := path.Base(file), arguments(args)
	if len(words) > 1 && words[0] == "dev" {
		return "evener-dev " + words[1]
	}
	if name != "git" && name != "go" {
		return name
	}
	for i := 0; i < len(words); i++ {
		switch {
		case words[i] == "-C" || words[i] == "-c":
			i++
		case words[i] == "list" && slices.Contains(words, "-test"):
			return name + " list -test"
		case !strings.HasPrefix(words[i], "-"):
			return name + " " + words[i]
		}
	}
	return name
}

// openKind reads an open call's flags: a file created or truncated is the
// run's own output, and O_PATH or O_DIRECTORY opens a path without its
// contents. A file opened for both may hold contents the run did not write.
func openKind(flags string) Touch {
	switch {
	case strings.Contains(flags, "O_RDWR") && !strings.Contains(flags, "O_EXCL") && !strings.Contains(flags, "O_TRUNC") && !strings.Contains(flags, "O_TMPFILE"):
		return Read | Written
	case strings.Contains(flags, "O_CREAT"), strings.Contains(flags, "O_TRUNC"), strings.Contains(flags, "O_WRONLY"), strings.Contains(flags, "O_TMPFILE"):
		return Written
	case strings.Contains(flags, "O_PATH"), strings.Contains(flags, "O_DIRECTORY"):
		return Asked
	}
	return Read
}

func (s *reducer) touch(p *process, name string, how Touch) {
	if s.written[name] {
		return
	}
	s.written[name] = how&Written != 0
	if s.trace.Touched[name] == nil {
		s.trace.Touched[name] = map[string]Touch{}
	}
	s.trace.Touched[name][p.name] |= how
}

// descriptorPath is the path strace -y prints after a descriptor, as in
// "3</repo/go.mod>", less the mark the kernel adds to one no longer there.
// Sockets and pipes have none.
func descriptorPath(arg string) (string, bool) {
	_, rest, ok := strings.Cut(arg, "<")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, ">")
	name = strings.TrimSuffix(unescape(name), " (deleted)")
	return name, ok && path.IsAbs(name)
}

// quoted is the value of a string argument, "" when strace printed a pointer.
func quoted(arg string) (string, bool) {
	if len(arg) < 2 || arg[0] != '"' {
		return "", false
	}
	end := strings.LastIndexByte(arg, '"')
	if end <= 0 {
		return "", false
	}
	return unescape(arg[1:end]), true
}

// unescape undoes strace's string escapes: \xhh, one to three octal digits,
// and C's letters.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			out.WriteByte(s[i])
			continue
		}
		i++
		digits := 0
		for digits < 3 && i+digits < len(s) && s[i+digits] >= '0' && s[i+digits] <= '7' {
			digits++
		}
		switch {
		case digits > 0:
			v, _ := strconv.ParseUint(s[i:i+digits], 8, 16)
			out.WriteByte(byte(v))
			i += digits - 1
		case s[i] == 'x' && i+2 < len(s):
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			out.WriteByte(byte(v))
			i += 2
		default:
			if at := strings.IndexByte("abtnvfr", s[i]); at >= 0 {
				out.WriteByte("\a\b\t\n\v\f\r"[at])
			} else {
				out.WriteByte(s[i])
			}
		}
	}
	return out.String()
}
