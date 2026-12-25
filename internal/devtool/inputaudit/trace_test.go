package inputaudit

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

func parse(t *testing.T, lines ...string) *trace {
	t.Helper()
	seen, err := parseTrace(strings.NewReader(strings.Join(lines, "\n")+"\n"), "/repo/pkg", func() {})
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

func wantPaths(t *testing.T, seen *trace, want map[string]touchKind) {
	t.Helper()
	if !maps.Equal(seen.Paths, want) {
		t.Errorf("paths = %v\nwant    %v", seen.Paths, want)
	}
	if len(seen.Unplaced) != 0 {
		t.Errorf("unplaced: %v", seen.Unplaced)
	}
}

func wantBy(t *testing.T, seen *trace, name string, want map[string]touchKind) {
	t.Helper()
	if !maps.Equal(seen.By[name], want) {
		t.Errorf("%s touched by %v, want %v", name, seen.By[name], want)
	}
}

func TestTraceReducesEachKindOfAccess(t *testing.T) {
	seen := parse(t,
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
	wantPaths(t, seen, map[string]touchKind{
		"/bin/pkg.test":        didRead,
		"/repo/data.txt":       didRead,
		"/repo/link":           didRead,
		"/repo/target":         didRead,
		"/repo/dir":            didRead | didList,
		`/repo/dir/a, "b".txt`: didStat,
		"/repo/pkg/nope":       wasAbsent,
		"/repo/pkg/out":        didWrite,
		"/repo/pkg/lock":       didRead | didWrite,
		"/repo/é>":             didRead,
	})
	wantBy(t, seen, "/repo/data.txt", map[string]touchKind{"pkg.test": didRead})
	if !seen.Programs["/bin/pkg.test"] {
		t.Errorf("programs = %v", seen.Programs)
	}
}

// A child's calls can print before the clone that made it returns, and calls
// of different threads interleave, so a relative path has to follow the
// directory of the process that used it.
func TestTraceFollowsWorkingDirectoriesAcrossProcesses(t *testing.T) {
	seen := parse(t,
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
	wantPaths(t, seen, map[string]touchKind{
		"/bin/pkg.test": didRead, "/usr/bin/git": didRead, "/repo/other": didStat, "/repo/moved": didStat,
		"/repo/pkg/beside": didStat, "/repo/pkg/mine": didStat, "/repo/other/theirs": didStat, "/repo/moved/shared": didStat,
	})
	wantBy(t, seen, "/repo/other/theirs", map[string]touchKind{"git ls-files<pkg.test": didStat})
}

// A runner and a test it starts both touch the file: the first of them must not
// hide the other, or a reader no rule knows passes for one a rule does.
func TestTraceNamesEveryProgramThatTouchedAPath(t *testing.T) {
	seen := parse(t,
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
	wantBy(t, seen, "/repo/pkg/both", map[string]touchKind{
		"evener-dev hub-shards": didRead | didStat, "pkg.test<evener-dev hub-shards": didStat | didWrite,
	})
}

// The kernel gives a thread that executes a program its process's id, and
// strace finishes the call under that id.
func TestTraceFollowsAProgramExecutedFromAThread(t *testing.T) {
	seen := parse(t,
		`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=0xc0, flags=CLONE_VM|CLONE_FS|CLONE_THREAD) = 11`,
		`11 execve("/usr/bin/env", ["env"], 0x7ff /* 9 vars */ <pid changed to 10 ...>`,
		`10 +++ superseded by execve in pid 11 +++`,
		`10 <... execve resumed>) = 0`,
		`10 access("after", R_OK) = 0`,
	)
	wantPaths(t, seen, map[string]touchKind{"/bin/pkg.test": didRead, "/usr/bin/env": didRead, "/repo/pkg/after": didStat})
	wantBy(t, seen, "/repo/pkg/after", map[string]touchKind{"env<pkg.test": didStat})
}

// What a program learns from a file it touches can be nothing: git finds a
// clean checkout clean, and a build leaves tests out. The same programs asked
// for something else do depend on the file.
func TestTraceLeavesOutTouchesNoChangeCanAlter(t *testing.T) {
	stat := `newfstatat(AT_FDCWD</repo/pkg>, "%s", {st_mode=S_IFREG|0644, st_size=0, ...}, 0) = 0`
	read := `openat(AT_FDCWD</repo/pkg>, "%s", O_RDONLY) = 3<%[1]s>`
	write := `openat(AT_FDCWD</repo/pkg>, "%s", O_WRONLY|O_CREAT|O_TRUNC, 0644) = 3<%[1]s>`
	for _, tc := range []struct {
		argv, call, file string
		kept             bool
	}{
		{`"git", "-c", "a.b=c", "status", "--porcelain"`, stat, "/repo/a.go", false},
		{`"git", "--no-optional-locks", "status"`, read, "/repo/.gitignore", false},
		{`"git", "describe", "--dirty"`, stat, "/repo/a.go", false},
		{`"git", "status"`, read, "/repo/.git/HEAD", true},
		{`"git", "ls-files"`, stat, "/repo/a.go", true},
		{`"git", "diff", "status"`, stat, "/repo/a.go", true},
		{`"go", "-C", "status", "build"`, read, "/repo/a_test.go", false},
		{`"go", "build", "./x"`, read, "/repo/a.go", true},
		{`"go", "build"`, write, "/repo/a_test.go", true},
		{`"go", "test", "./x"`, stat, "/repo/a_test.go", false},
		{`"go", "test", "./x"`, read, "/repo/a_test.go", true},
		{`"go", "list", "-test"`, stat, "/repo/a_test.go", true},
		{`"other", "status"`, stat, "/repo/a_test.go", true},
	} {
		program, _ := quoted(strings.Split(tc.argv, ",")[0])
		seen := parse(t,
			`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
			`10 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 11`,
			`11 execve("/bin/`+program+`", [`+tc.argv+`], 0x7ff /* 9 vars */) = 0`,
			`11 `+fmt.Sprintf(tc.call, tc.file),
		)
		if _, kept := seen.Paths[tc.file]; kept != tc.kept {
			t.Errorf("[%s] touching %s: kept = %v, want %v", tc.argv, tc.file, kept, tc.kept)
		}
	}
}

// How the command ended is its own process's end, not a child's, and a process
// that never ended is one it left running.
func TestTraceTellsTheCommandsEndFromItsChildrens(t *testing.T) {
	seen := parse(t,
		`10 execve("/bin/sh", ["sh"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`11 execve("/bin/false", ["false"], 0x7ff /* 9 vars */) = 0`,
		`11 +++ exited with 1 +++`,
		`10 <... clone resumed>) = 11`,
		`10 clone(child_stack=NULL, flags=SIGCHLD) = 12`,
		`12 execve("/bin/sleep", ["sleep", "9"], 0x7ff /* 9 vars */) = 0`,
		`10 +++ superseded by execve in pid 13 +++`,
		`10 +++ killed by SIGKILL +++`,
	)
	if seen.Exit != "killed by SIGKILL" {
		t.Errorf("exit = %q", seen.Exit)
	}
	if got := slices.Sorted(maps.Keys(seen.Left)); !slices.Equal(got, []string{"sleep"}) {
		t.Errorf("left running = %q, want sleep", got)
	}
}

// Two processes created at once leave open which one a new process came from,
// until it shows its own directory. A path before that is named, not dropped.
func TestTraceNamesAPathItCannotPlace(t *testing.T) {
	lines := []string{
		`10 chdir("/repo/pkg") = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD) = 11`,
		`11 chdir("/repo/other") = 0`,
		`10 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`11 clone(child_stack=NULL, flags=SIGCHLD <unfinished ...>`,
		`12 access("early", F_OK) = 0`,
		`12 openat(AT_FDCWD</repo/other>, "/etc/hosts", O_RDONLY) = 3</etc/hosts>`,
		`12 access("later", F_OK) = 0`,
	}
	if seen, err := parseTrace(strings.NewReader(strings.Join(lines, "\n")+"\n"), "/repo/pkg", func() {}); err != nil {
		t.Fatal(err)
	} else if !seen.Unplaced["early"] || len(seen.Unplaced) != 1 || seen.Paths["/repo/other/later"] == 0 {
		t.Errorf("unplaced %v, paths %v", seen.Unplaced, seen.Paths)
	}
}

func TestTraceReportsPeersOutsideLoopback(t *testing.T) {
	seen := parse(t,
		`10 connect(3<socket:[1]>, {sa_family=AF_INET, sin_port=htons(8080), sin_addr=inet_addr("127.0.0.1")}, 16) = 0`,
		`10 connect(3<socket:[1]>, {sa_family=AF_INET6, sin6_port=htons(80), sin6_flowinfo=htonl(0), inet_pton(AF_INET6, "::1", &sin6_addr), sin6_scope_id=0}, 28) = 0`,
		`10 connect(3<socket:[1]>, {sa_family=AF_INET, sin_port=htons(443), sin_addr=inet_addr("192.0.2.7")}, 16) = -1 EINPROGRESS (Operation now in progress)`,
		`10 sendto(3<socket:[1]>, "q", 1, 0, {sa_family=AF_INET, sin_port=htons(53), sin_addr=inet_addr("192.0.2.53")}, 16) = 1`,
		`10 connect(3<socket:[1]>, {sa_family=AF_UNIX, sun_path="/run/daemon.sock"}, 110) = 0`,
	)
	got := slices.Sorted(maps.Keys(seen.Network))
	want := []string{"192.0.2.53 port 53", "192.0.2.7 port 443", "unix /run/daemon.sock"}
	if !slices.Equal(got, want) {
		t.Errorf("network = %q, want %q", got, want)
	}
}
