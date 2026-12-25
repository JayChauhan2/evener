package inputaudit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// touchKind is how a traced run touched one path.
type touchKind uint8

const (
	// didRead is a path opened for reading, executed, or a link followed.
	didRead touchKind = 1 << iota
	// didList is a directory whose entries were read.
	didList
	// didStat is a path whose existence, type, size or time was asked for.
	didStat
	// wasAbsent is a path looked for and not there.
	wasAbsent
	// didWrite is a path the run created, changed or removed. What the run
	// reads back afterwards is its own output, so no didRead follows a didWrite.
	didWrite
)

// trace is what one run touched, across every process the command started,
// which is what a test that shells out to git, bash or the go command needs.
// Paths are absolute. It cannot show the clock, which programs read without a
// system call, or an environment variable, which no system call reports.
type trace struct {
	Paths map[string]touchKind
	// By holds, for each path, every program that touched it and how. A
	// program another one started is named with it, as in "git status<go build"
	// for the git a build starts.
	By map[string]map[string]touchKind
	// Programs are the files executed, and Left the programs of processes the
	// command left running when it ended.
	Programs, Left map[string]bool
	// Exit is how the command ended, as in "exited with 0".
	Exit string
	// Network is each address reached outside loopback, and each unix socket.
	Network map[string]bool
	// Unplaced are relative paths whose working directory was unknown.
	Unplaced map[string]bool
}

// syscalls are the calls traced: every call that takes a path, process
// creation, directory listing, and the calls that name a network peer.
const syscalls = "trace=%file,%process,getdents64,fchdir,connect,sendto,sendmsg,sendmmsg"

// signals leaves out the two that fill a trace. strace says nothing of the end
// of a process killed by a signal it was not asked to show.
const signals = "signal=!urg,chld"

// Tracer is the strace that can trace from here, or why there is none. A
// process under a trace cannot start another.
func Tracer() (string, error) {
	strace, err := exec.LookPath("strace")
	if err != nil {
		return "", fmt.Errorf("tracing needs strace: %w", err)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err == nil && !strings.Contains(string(status), "\nTracerPid:\t0\n") {
		return "", ErrTraced
	}
	return strace, err
}

// ErrTraced says this process is itself being traced.
var ErrTraced = errors.New("this process is already traced")

// settle is how long what a command left running has to end by itself. The
// command's result is fixed by then, so nothing seen later could bear on it.
const settle = time.Second

// runTraced runs cmd under strace until it ends, and reduces what it and its
// children did. The error is the tracer's; how the command ended is in the
// trace.
func runTraced(cmd *exec.Cmd) (*trace, error) {
	strace, err := Tracer()
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	// strace opens the pipe through this process's descriptor table, so the
	// traced command never inherits it.
	args := []string{
		"strace", "-f", "--quiet=attach,personality", "--interruptible=waiting", "--seccomp-bpf", "-y", "-x", "-s", "128", "-e", syscalls, "-e", signals,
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
	seen, err := parseTrace(r, cmd.Dir, func() {
		// strace follows every process to its end, and a daemon has none. It
		// kills what it still traces when it is told to stop.
		time.AfterFunc(settle, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })
	})
	if exit := <-exited; err == nil && seen.Exit == "" {
		err = fmt.Errorf("the trace ended before the command: %w", exit)
	}
	return seen, err
}

// process is the state a thread shares with its process: the working
// directory, the program it runs, and that program's name in trace.By.
type process struct {
	cwd, program, name string
}

type reducer struct {
	*trace
	procs map[int]*process
	// pending holds each thread's call that has started and not returned.
	pending map[int]string
	first   *process
	root    int
	// running are the threads the trace has shown and not seen exit. A clone
	// can return after its child's exit, and in a container it returns an id
	// the trace does not use, so procs holds threads that are not there.
	running map[int]bool
	ended   func()
}

// parseTrace reduces strace -f -y output. dir is the traced command's
// directory, and ended is called when the command itself has exited.
func parseTrace(r io.Reader, dir string, ended func()) (*trace, error) {
	s := &reducer{
		trace: &trace{
			Paths: map[string]touchKind{}, By: map[string]map[string]touchKind{},
			Programs: map[string]bool{}, Network: map[string]bool{}, Left: map[string]bool{}, Unplaced: map[string]bool{},
		},
		procs: map[int]*process{}, pending: map[int]string{},
		first: &process{cwd: dir}, running: map[int]bool{}, ended: ended,
	}
	in := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := in.ReadString('\n')
		if line != "" {
			s.line(strings.TrimSuffix(line, "\n"))
		}
		if errors.Is(err, io.EOF) {
			for pid := range s.running {
				s.Left[s.process(pid).program] = true
			}
			return s.trace, nil
		}
		if err != nil {
			return s.trace, err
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
	rest = strings.TrimLeft(rest, " ")
	switch {
	case strings.HasPrefix(rest, "---"):
		return
	case strings.HasPrefix(rest, "+++ superseded"):
		// Another thread executed a program and took this one's id.
		return
	case strings.HasPrefix(rest, "+++ "):
		delete(s.procs, pid)
		delete(s.pending, pid)
		delete(s.running, pid)
		if pid == s.root && s.Exit == "" {
			s.Exit = strings.Trim(rest, "+ ")
			s.ended()
		}
		return
	}
	s.running[pid] = true
	if strings.HasSuffix(rest, unfinished) {
		s.process(pid)
		s.pending[pid] = strings.TrimSuffix(rest, unfinished)
		return
	}
	if m := pidChanged.FindStringSubmatchIndex(rest); m != nil {
		// A thread that executes a program takes its process's id.
		leader, _ := strconv.Atoi(rest[m[2]:m[3]])
		s.procs[leader] = s.process(pid)
		delete(s.running, pid)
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
		s.apply(pid, c)
	}
}

// process is the state of a thread, taken from the thread that is creating
// it when its own first call prints before the clone that made it returns.
func (s *reducer) process(pid int) *process {
	if p := s.procs[pid]; p != nil {
		return p
	}
	p := &process{}
	if s.root == 0 {
		s.root, p = pid, s.first
	}
	var parent *process
	creators := 0
	for creator, call := range s.pending {
		if isClone(call) && s.procs[creator] != nil {
			parent = s.procs[creator]
			creators++
		}
	}
	if creators == 1 {
		copied := *parent
		p = &copied
	}
	s.procs[pid] = p
	return p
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
	inetPeer  = regexp.MustCompile(`sa_family=AF_INET6?,.*?sin6?_port=htons\((\d+)\).*?(?:inet_addr\(|inet_pton\(AF_INET6, )"([^"]+)"`)
	unixPeer  = regexp.MustCompile(`sa_family=AF_UNIX, sun_path=(@?"(?:[^"\\]|\\.)*")`)
	cloneFlag = regexp.MustCompile(`flags=([A-Z_|]+)`)
	execArg   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
)

func (s *reducer) apply(pid int, c call) {
	p := s.process(pid)
	switch {
	case isClone(c.name):
		child, err := strconv.Atoi(c.result)
		if err != nil {
			return
		}
		flags := ""
		if m := cloneFlag.FindStringSubmatch(strings.Join(c.args, " ")); m != nil {
			flags = m[1]
		}
		if strings.Contains(flags, "CLONE_THREAD") {
			s.procs[child] = p
		} else if known := s.procs[child]; known == nil || known.cwd == "" {
			copied := *p
			s.procs[child] = &copied
		}
		return
	case strings.HasPrefix(c.name, "exit"):
		delete(s.procs, pid)
		return
	case c.name == "connect" || strings.HasPrefix(c.name, "send"):
		s.peers(strings.Join(c.args, ", "))
		return
	case len(c.args) == 0:
		return
	case c.name == "getdents64":
		if dir, ok := descriptorPath(c.args[0]); ok {
			s.touch(p, dir, didList)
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
		// A process whose creation the trace interleaved with another's shows
		// where it runs in its first call that names the directory.
		if ok && strings.HasPrefix(c.args[position[0]], "AT_FDCWD") {
			p.cwd = base
		}
	}
	if path.IsAbs(name) {
		return path.Clean(name), true
	}
	if !ok {
		return "", false
	}
	if base == "" {
		s.Unplaced[name] = true
		return "", false
	}
	return path.Join(base, name), true
}

func (s *reducer) access(p *process, c call, name string) {
	failed := strings.HasPrefix(c.result, "-1 ")
	missing := strings.HasPrefix(c.result, "-1 ENOENT") || strings.HasPrefix(c.result, "-1 ENOTDIR")
	switch {
	case (readCalls[c.name] || statCalls[c.name]) && missing:
		s.touch(p, name, wasAbsent)
	case statCalls[c.name]:
		s.touch(p, name, didStat)
		if c.name == "chdir" && !failed {
			p.cwd = name
		}
	case strings.HasPrefix(c.name, "exec"):
		if failed {
			s.touch(p, name, didStat)
			return
		}
		startedBy := p.program
		p.program = programName(name, c.args)
		p.name = p.program
		if startedBy != "" {
			p.name += "<" + startedBy
		}
		s.Programs[name] = true
		s.touch(p, name, didRead)
	case strings.HasPrefix(c.name, "open"):
		how := openKind(strings.Join(c.args[1:], ","))
		if failed && how&didWrite == 0 {
			how = didStat
		}
		// The descriptor names the file a symbolic link led to.
		if target, ok := descriptorPath(c.result); ok && target != name {
			s.touch(p, target, how)
		}
		s.touch(p, name, how)
	case readCalls[c.name]:
		s.touch(p, name, didRead)
	case !failed:
		s.touch(p, name, didWrite)
	}
}

// programName is the program an exec call starts, with the command for git, go
// and evener-dev, whose commands depend on different files. evener-dev goes by
// that name whatever its binary is called: go run calls it "bin".
func programName(file string, args []string) string {
	name := path.Base(file)
	if len(args) < 2 {
		return name
	}
	words := execArg.FindAllString(args[1], -1)
	if len(words) > 2 {
		if group, _ := quoted(words[1]); group == "dev" {
			command, _ := quoted(words[2])
			return "evener-dev " + command
		}
	}
	if name != "git" && name != "go" {
		return name
	}
	for i := 1; i < len(words); i++ {
		word, _ := quoted(words[i])
		switch {
		case word == "-C" || word == "-c":
			i++
		case !strings.HasPrefix(word, "-"):
			return name + " " + word
		}
	}
	return name
}

// changesNothing reports a touch through which no change to the file can pass a
// run that should have failed.
//
// git status and describe compare the tree with HEAD, for a build's version
// stamp among others. CI checks out a clean tree, so the files in it never
// alter the answer. Only what the run itself writes does.
//
// The go command looks at every file of a package it loads, but builds with a
// package's tests only when it tests or vets that package, and then it reads
// them. A test file whose package clause or imports do not parse, or that names
// another package, does stop every command that loads the package. It stops the
// package's own tests too, and a change to the file runs those.
func changesNothing(program, name string, how touchKind) bool {
	switch program {
	case "git status", "git describe":
		return how&didWrite == 0 && !strings.Contains(name, "/.git/")
	case "go build", "go install", "go run":
		return how&didWrite == 0 && strings.HasSuffix(name, "_test.go")
	case "go test", "go vet":
		return how == didStat && strings.HasSuffix(name, "_test.go")
	}
	return false
}

// openKind reads an open call's flags: a file created or truncated is the
// run's own output, and O_PATH or O_DIRECTORY opens a path without its
// contents. A file opened for both may hold contents the run did not write.
func openKind(flags string) touchKind {
	switch {
	case strings.Contains(flags, "O_RDWR") && !strings.Contains(flags, "O_EXCL") && !strings.Contains(flags, "O_TRUNC") && !strings.Contains(flags, "O_TMPFILE"):
		return didRead | didWrite
	case strings.Contains(flags, "O_CREAT"), strings.Contains(flags, "O_TRUNC"), strings.Contains(flags, "O_WRONLY"), strings.Contains(flags, "O_TMPFILE"):
		return didWrite
	case strings.Contains(flags, "O_PATH"), strings.Contains(flags, "O_DIRECTORY"):
		return didStat
	}
	return didRead
}

func (s *reducer) touch(p *process, name string, how touchKind) {
	if changesNothing(p.program, name, how) {
		return
	}
	if s.Paths[name]&didWrite != 0 {
		return
	}
	s.Paths[name] |= how
	if s.By[name] == nil {
		s.By[name] = map[string]touchKind{}
	}
	s.By[name][p.name] |= how
}

func (s *reducer) peers(args string) {
	for _, m := range inetPeer.FindAllStringSubmatch(args, -1) {
		if host := m[2]; !strings.HasPrefix(host, "127.") && host != "::1" && host != "0.0.0.0" && host != "::" && !strings.HasPrefix(host, "::ffff:127.") {
			s.Network[host+" port "+m[1]] = true
		}
	}
	for _, m := range unixPeer.FindAllStringSubmatch(args, -1) {
		abstract := strings.HasPrefix(m[1], "@")
		if name, ok := quoted(strings.TrimPrefix(m[1], "@")); ok {
			if abstract {
				name = "@" + name
			}
			s.Network["unix "+name] = true
		}
	}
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
