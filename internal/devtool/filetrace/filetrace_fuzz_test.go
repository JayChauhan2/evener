package filetrace

import (
	"fmt"
	"path"
	"strings"
	"testing"
)

// FuzzParseTrace drives the reducer with a trace no kernel promised to keep
// well formed, then with one good line whose file name the input chooses. A
// name lost or misread there is an input the input trace would not report.
//
// The oracle: nothing panics, every path reported is absolute, and a file
// opened under any name comes back under exactly that name, whichever of
// strace's escapes spelled it and whatever came before it in the trace.
func FuzzParseTrace(f *testing.F) {
	for _, seed := range []struct{ trace, name string }{
		{`10 execve("/bin/pkg.test", ["pkg.test"], 0x7ff /* 9 vars */) = 0`, "data.txt"},
		{"10 clone(child_stack=NULL, flags=CLONE_VM|SIGCHLD <unfinished ...>\n11 chdir(\"/other\") = 0\n10 <... clone resumed>) = 11", `a, "b").txt`},
		{`10 getdents64(4</repo/dir>, 0xc000 /* 3 entries */, 8192) = 72`, "é> (deleted)x"},
		{"10 getdents64() = 0\n10 fchdir() = 0\n10 openat() = 3", `back\slash`},
		{`10 connect(3<socket:[1]>, {sa_family=AF_UNIX, sun_path=@"x"}, 110) = 0`, "<...>"},
		{"11 execve(\"/usr/bin/env\", [\"env\"], 0x7ff <pid changed to 10 ...>\n10 <... execve resumed>) = 0", "\n\t\x01"},
	} {
		f.Add(seed.trace, seed.name)
	}
	f.Fuzz(func(t *testing.T, before, name string) {
		if strings.ContainsRune(name, 0) || len(name) > 255 {
			t.Skip("no file has this name")
		}
		seen, _, err := parse(strings.NewReader(before), "/repo/pkg", func() {})
		if err != nil {
			t.Fatal(err)
		}
		for file := range seen.Touched {
			if !path.IsAbs(file) {
				t.Errorf("path %q is not absolute", file)
			}
		}
		// A process of its own, so nothing before it can name its directory.
		const pid = "4194304"
		if strings.Contains(before, pid) {
			t.Skip("the trace already has this process")
		}
		want := path.Join("/fuzzed/dir", name)
		for _, escape := range []string{`\%03o`, `\x%02x`} {
			line := pid + ` openat(AT_FDCWD</elsewhere>, "/fuzzed/dir/` + escaped(name, escape) + `", O_RDONLY) = -1 EACCES (Permission denied)`
			seen, _, err := parse(strings.NewReader(before+"\n"+line+"\n"), "/repo/pkg", func() {})
			if err != nil {
				t.Fatal(err)
			}
			if seen.Touched[want] == nil {
				t.Errorf("%q spelled with %s is missing from %q", want, escape, seen.Touched)
			}
		}
	})
}

// escaped spells name as strace does inside quotes, with format for the bytes
// it does not print as they are.
func escaped(name, format string) string {
	var out strings.Builder
	for _, b := range []byte(name) {
		switch {
		case b == '"' || b == '\\':
			out.WriteByte('\\')
			out.WriteByte(b)
		case b < ' ' || b > '~':
			fmt.Fprintf(&out, format, b)
		default:
			out.WriteByte(b)
		}
	}
	return out.String()
}
