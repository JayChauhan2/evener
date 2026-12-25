package filetrace

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

func parseLines(t *testing.T, lines ...string) *Trace {
	t.Helper()
	seen, _, err := parse(strings.NewReader(strings.Join(lines, "\n")+"\n"), "/repo/pkg", func() {})
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

// touched is how a path was touched, whoever did it.
func touched(seen *Trace) map[string]Touch {
	all := map[string]Touch{}
	for name, by := range seen.Touched {
		for _, how := range by {
			all[name] |= how
		}
	}
	return all
}

func wantPaths(t *testing.T, seen *Trace, want map[string]Touch) {
	t.Helper()
	if got := touched(seen); !maps.Equal(got, want) {
		t.Errorf("touched = %v\nwant      %v", got, want)
	}
	if len(seen.Unplaced) != 0 {
		t.Errorf("unplaced: %v", seen.Unplaced)
	}
}

func wantBy(t *testing.T, seen *Trace, name string, want map[string]Touch) {
	t.Helper()
	if !maps.Equal(seen.Touched[name], want) {
		t.Errorf("%s touched by %v, want %v", name, seen.Touched[name], want)
	}
}

func TestTraceReducesEachKindOfAccess(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/bin/pkg.test", ["pkg.test", "-test.v"], 0x7ff /* 9 vars */) = 0`,
		`10 openat(AT_FDCWD</repo/pkg>, "../data.txt", O_RDONLY|O_CLOEXEC) = 3</repo/data.txt>`,
		`10 openat(AT_FDCWD</repo/pkg>, "/repo/link", O_RDONLY) = 3</repo/target>`,
		`10 openat(AT_FDCWD</repo/pkg>, "/repo/dir", O_RDONLY|O_CLOEXEC) = 4</repo/dir>`,
		`10 getdents64(4</repo/dir>, 0xc000 /* 3 entries */, 8192) = 72`,
		`10 newfstatat(4</repo/dir>, "a, \"b\".txt", {st_mode=S_IFREG|0644, st_size=0, ...}, 0) = 0`,
		`10 statx(AT_FDCWD</repo/pkg>, "nope", 0, 0, 0x7ff) = -1 ENOENT (No such file or directory)`,
		`10 openat(AT_FDCWD</repo/pkg>, "out", O_RDWR|O_CREAT|O_EXCL, 0600) = 5</repo/pkg/out>`,
		`10 openat(AT_FDCWD</repo/pkg>, "out", O_RDONLY) = 5</repo/pkg/out>`,
		`10 openat(AT_FDCWD</repo/pkg>, "lock", O_RDWR|O_CREAT, 0600) = 5</repo/pkg/lock>`,
		`10 openat(AT_FDCWD</repo/pkg>, "/repo/\303\251\76", O_RDONLY) = 5</repo/\303\251\76>`,
	)
	wantPaths(t, seen, map[string]Touch{
		"/bin/pkg.test":        Read,
		"/repo/data.txt":       Read,
		"/repo/link":           Read,
		"/repo/target":         Read,
		"/repo/dir":            Read | Listed,
		`/repo/dir/a, "b".txt`: Asked,
		"/repo/pkg/nope":       Absent,
		"/repo/pkg/out":        Written,
		"/repo/pkg/lock":       Read | Written,
		"/repo/é>":             Read,
	})
	wantBy(t, seen, "/repo/data.txt", map[string]Touch{"pkg.test": Read})
}

// A child's calls can print before the clone that made it returns, and calls
// of different threads interleave, so a relative path has to follow the
// directory of the process that used it.
func TestTraceFollowsWorkingDirectoriesAcrossProcesses(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=0xc0, flags=CLONE_VM|CLONE_FS|CLONE_THREAD) = 11`,
		`11 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD <unfinished ...>`,
		`12 access("beside", R_OK) = 0`,
		`12 chdir("/repo/other") = 0`,
		`12 execve("/usr/bin/git", ["git", "ls-files"], 0x7ff /* 9 vars */ <unfinished ...>`,
		`11 <... clone resumed>) = 12`,
		`12 <... execve resumed>) = 0`,
		`10 access("mine", R_OK) = 0`,
		`12 access("theirs", R_OK <unfinished ...>`,
		`10 chdir("/repo/moved") = 0`,
		`12 <... access resumed>) = 0`,
		`11 access("shared", R_OK) = 0`,
	)
	wantPaths(t, seen, map[string]Touch{
		"/bin/pkg.test": Read, "/usr/bin/git": Read, "/repo/other": Asked, "/repo/moved": Asked,
		"/repo/pkg/beside": Asked, "/repo/pkg/mine": Asked, "/repo/other/theirs": Asked, "/repo/moved/shared": Asked,
	})
	wantBy(t, seen, "/repo/other/theirs", map[string]Touch{"git ls-files<pkg.test": Asked})
}

// A runner and a test it starts both touch the file: the first of them must not
// hide the other, or a reader no rule knows passes for one a rule does.
func TestTraceNamesEveryProgramThatTouchedAPath(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/tmp/go-build1/exe/bin", ["bin", "dev", "hub-shards", "-v"], 0x7ff /* 9 vars */) = 0`,
		`10 openat(AT_FDCWD</repo/pkg>, "both", O_RDONLY) = 3</repo/pkg/both>`,
		`10 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 11`,
		`11 access("both", R_OK) = 0`,
		`11 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
		`11 newfstatat(AT_FDCWD</repo/pkg>, "both", {st_mode=S_IFREG|0644, st_size=0, ...}, 0) = 0`,
		`11 openat(AT_FDCWD</repo/pkg>, "both", O_WRONLY|O_TRUNC) = 3</repo/pkg/both>`,
		`12 execve("/bin/late", ["late"], 0x7ff /* 9 vars */) = 0`,
		`12 openat(AT_FDCWD</repo/pkg>, "both", O_RDONLY) = 3</repo/pkg/both>`,
	)
	wantBy(t, seen, "/repo/pkg/both", map[string]Touch{
		"evener-dev hub-shards": Read | Asked, "pkg.test<evener-dev hub-shards": Asked | Written,
	})
}

// The kernel gives a thread that executes a program its process's id, and
// strace finishes the call under that id.
func TestTraceFollowsAProgramExecutedFromAThread(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=0xc0, flags=CLONE_VM|CLONE_FS|CLONE_THREAD) = 11`,
		`11 execve("/usr/bin/env", ["env"], 0x7ff /* 9 vars */ <pid changed to 10 ...>`,
		`10 +++ superseded by execve in pid 11 +++`,
		`10 <... execve resumed>) = 0`,
		`10 access("after", R_OK) = 0`,
	)
	wantPaths(t, seen, map[string]Touch{"/bin/pkg.test": Read, "/usr/bin/env": Read, "/repo/pkg/after": Asked})
	wantBy(t, seen, "/repo/pkg/after", map[string]Touch{"env<pkg.test": Asked})
}

// How the command ended is its own process's end, not a child's.
func TestTraceTellsTheCommandsEndFromItsChildrens(t *testing.T) {
	lines := []string{
		`10 execve("/bin/sh", ["sh"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`11 execve("/bin/false", ["false"], 0x7ff /* 9 vars */) = 0`,
		`11 +++ exited with 1 +++`,
		`10 <... clone resumed>) = 11`,
		`10 +++ superseded by execve in pid 13 +++`,
	}
	for _, tc := range []struct {
		last          string
		ended, failed bool
	}{
		{`10 +++ exited with 0 +++`, true, false},
		{`10 +++ exited with 2 +++`, true, true},
		{`10 +++ killed by SIGKILL +++`, true, true},
		{`10 access("more", F_OK) = 0`, false, false},
	} {
		told := false
		seen, whole, err := parse(strings.NewReader(strings.Join(append(lines, tc.last), "\n")+"\n"), "/", func() { told = true })
		if err != nil || whole != tc.ended || told != tc.ended || (seen.Failed != "") != tc.failed {
			t.Errorf("after %s: whole %v, told %v, failed %q, %v", tc.last, whole, told, seen.Failed, err)
		}
	}
}

// Where a package's tests ran says which of its files the go command compiled,
// and their flags say what they were asked to do.
func TestTraceSaysWhereTestsRan(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/usr/bin/go", ["go", "test", "./..."], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 11`,
		`11 chdir("/repo/pkg/sub") = 0`,
		`11 execve("/tmp/go-build1/b001/sub.test", ["/tmp/go-build1/b001/sub.test", "-test.short=true", "-test.run=A, B"], 0x7ff /* 9 vars */) = 0`,
	)
	if got := seen.Tests["/repo/pkg/sub"]; len(seen.Tests) != 1 || !slices.Equal(got, []string{"/tmp/go-build1/b001/sub.test", "-test.short=true", "-test.run=A, B"}) {
		t.Errorf("tests ran in %q", seen.Tests)
	}
}

// git, go and evener-dev depend on different files by command.
func TestTraceNamesTheCommand(t *testing.T) {
	for argv, want := range map[string]string{
		`["git", "-c", "a.b=c", "--no-pager", "status", "-s"]`: "git status",
		`["git", "--version"]`:                                 "git",
		`["go", "-C", "vet", "build", "./x"]`:                  "go build",
		`["go", "list", "-deps", "./x"]`:                       "go list",
		`["go", "list", "-deps", "-test", "./x"]`:              "go list -test",
		`["go", "vet", "-test"]`:                               "go vet",
		`["renamed", "dev", "hub-shards", "-v"]`:               "evener-dev hub-shards",
		`["other", "status"]`:                                  "other",
	} {
		program, _ := quoted(argv[1:strings.IndexAny(argv, ",]")])
		seen := parseLines(t, `10 execve("/bin/`+program+`", `+argv+`, 0x7ff /* 9 vars */) = 0`)
		wantBy(t, seen, "/bin/"+program, map[string]Touch{want: Read})
	}
}

// Two processes created at once leave open which one a new process came from
// until each creation returns. What the new ones did by then, and what those
// they created did, happened where their creators were, in their names.
func TestTraceWaitsToLearnWhoCreatedAProcess(t *testing.T) {
	seen := parseLines(t,
		`10 execve("/bin/make", ["make"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD) = 11`,
		`11 chdir("other") = 0`,
		`11 execve("/bin/sh", ["sh"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`11 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`12 access("early", F_OK) = 0`,
		`13 access("early", F_OK) = 0`,
		`12 chdir("sub" <unfinished ...>`,
		`13 +++ exited with 0 +++`,
		`12 <... chdir resumed>) = 0`,
		`12 execve("/bin/cat", ["cat"], 0x7ff /* 9 vars */) = 0`,
		`12 clone(child_stack=NULL, flags=SIGCHLD) = 14`,
		`14 access("later", F_OK) = 0`,
		`10 <... clone resumed>) = 13`,
		`11 <... clone resumed>) = 2 /* 12 in strace's PID NS */`,
		`12 access("last", F_OK) = 0`,
	)
	wantBy(t, seen, "/repo/pkg/early", map[string]Touch{"make": Asked})
	wantBy(t, seen, "/repo/pkg/other/early", map[string]Touch{"sh<make": Asked})
	wantBy(t, seen, "/repo/pkg/other/sub/later", map[string]Touch{"cat<sh": Asked})
	wantBy(t, seen, "/repo/pkg/other/sub/last", map[string]Touch{"cat<sh": Asked})
	if len(seen.Unplaced) != 0 {
		t.Errorf("unplaced: %v", seen.Unplaced)
	}
}

// Where a process ran that nothing says who created is not known, but where the
// trace names its directory. A path before that is named, not dropped.
func TestTraceNamesAPathItCannotPlace(t *testing.T) {
	seen := parseLines(t,
		`10 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`11 access("early", F_OK) = 0`,
		`11 openat(AT_FDCWD</repo/other>, "/etc/hosts", O_RDONLY) = 3</etc/hosts>`,
		`11 access("later", F_OK) = 0`,
	)
	if !slices.Equal(seen.Unplaced, []string{"early"}) || seen.Touched["/repo/other/later"] == nil {
		t.Errorf("unplaced %v, touched %v", seen.Unplaced, seen.Touched)
	}
}

// The tracer follows what the command starts, and a program that the command
// leaves running does not hold it up.
func TestRunFollowsWhatTheCommandStarts(t *testing.T) {
	if os.Getenv("EVENER_STRACE_TESTS") == "" {
		t.Skip("needs strace; EVENER_STRACE_TESTS=1 runs it")
	}
	dir := testfs.CanonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "data"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for script, failed := range map[string]bool{
		"sleep 86400 & cat data & wait $!": false,
		"cat data; kill -KILL $$":          true,
		"cat data; exit 3":                 true,
		// The kernel numbers what a sandbox starts from 1 again.
		"unshare --user --map-root-user --pid --fork sh -c 'cat data; exit'": false,
	} {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
		cmd.Dir = dir
		seen, err := Run(cmd)
		if err != nil {
			t.Fatal(err)
		}
		wantBy(t, seen, filepath.Join(dir, "data"), map[string]Touch{"cat<sh": Read})
		if (seen.Failed != "") != failed {
			t.Errorf("%s: failed = %q", script, seen.Failed)
		}
	}
}
