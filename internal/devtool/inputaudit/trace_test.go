package inputaudit

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func parse(t *testing.T, lines ...string) *trace {
	t.Helper()
	seen, err := parseTrace(strings.NewReader(strings.Join(lines, "\n")+"\n"), "/repo/pkg")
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
	if seen.Unplaced != 0 {
		t.Errorf("%d paths unplaced", seen.Unplaced)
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
	if by := seen.By["/repo/data.txt"]; by != "pkg.test" {
		t.Errorf("reader = %q", by)
	}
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
	if by := seen.By["/repo/other/theirs"]; by != "git<pkg.test" {
		t.Errorf("reader = %q", by)
	}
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
	if by := seen.By["/repo/pkg/after"]; by != "env<pkg.test" {
		t.Errorf("reader = %q", by)
	}
}

// The go command stamps a build with whether git finds the tree clean, and git
// asks about every tracked file to say. What a test has git look at counts.
func TestTraceLeavesOutTheTreeComparisonOfABuildStamp(t *testing.T) {
	seen := parse(t,
		`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`,
		`10 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 11`,
		`11 execve("/go/bin/go", ["go", "build"], 0x7ff /* 9 vars */) = 0`,
		`11 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 12`,
		`12 execve("/usr/bin/git", ["git", "status"], 0x7ff /* 9 vars */) = 0`,
		`12 newfstatat(AT_FDCWD</repo/pkg>, "/repo/stamped", {st_mode=S_IFREG|0644, st_size=0, ...}, 0) = 0`,
		`12 openat(AT_FDCWD</repo/pkg>, "/repo/.git/HEAD", O_RDONLY) = 3</repo/.git/HEAD>`,
		`10 clone(child_stack=NULL, flags=CLONE_VM|CLONE_VFORK|SIGCHLD) = 13`,
		`13 execve("/usr/bin/git", ["git", "status"], 0x7ff /* 9 vars */) = 0`,
		`13 newfstatat(AT_FDCWD</repo/pkg>, "/repo/asked", {st_mode=S_IFREG|0644, st_size=0, ...}, 0) = 0`,
	)
	wantPaths(t, seen, map[string]touchKind{
		"/bin/pkg.test": didRead, "/go/bin/go": didRead, "/usr/bin/git": didRead,
		"/repo/.git/HEAD": didRead, "/repo/asked": didStat,
	})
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
