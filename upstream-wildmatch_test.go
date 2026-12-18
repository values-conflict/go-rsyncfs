package rsyncfs

// Port of the upstream testsuite test wildmatch_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: wildmatch() is how a daemon reads the wildcards in a client's path arguments, and its rules are not those of a shell or of any Go package: "[!x]" and "[^x]" both negate a class, "[[:alpha:]]" names a class, "*" and "?" stop at a "/" which "**" crosses, and a malformed pattern matches nothing.  The test runs the C helper over wildtest.txt, 144 patterns which pin each of those rules and the recursion limits.
//
// Our implementation: wildmatch (server-wildmatch.go) is a port of the same function, used by expandWildcards for each component of a requested path.  A client has no way to expand a pattern on its own side, so a pattern which means something else to us than to a real daemon is not just a different answer: the client refuses the names it did not ask for (Go's path.Match reads "[!a]*" as a class holding "!" and "a", so it sent the file "apple").
//
// Oracle: every line of wildtest.txt gives the result the C helper gives, which is read from the submodule when it is checked out (the file is GPL, so no copy of it lives here).  A table of the cases which matter most does not need it, and TestIntegration_RsyncClientRequests compares the whole path against a real daemon.

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestUpstream_Wildmatch_Vectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRootDir(t), ".upstream", "wildtest.txt"))
	if err != nil {
		t.Skipf("no wildtest.txt: %v", err)
	}
	ran := 0
	for n, line := range strings.Split(string(data), "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		want, text, pattern, err := parseWildVector(line)
		if err != nil {
			t.Fatalf("wildtest.txt line %d: %v", n+1, err)
		}
		if got := wildmatch(pattern, text); got != want {
			t.Errorf("wildtest.txt line %d: wildmatch(%q, %q) = %v, want %v", n+1, pattern, text, got, want)
		}
		ran++
	}
	if ran < 100 {
		t.Fatalf("only %d vectors in wildtest.txt, which has more", ran)
	}
}

// parseWildVector reads one line of wildtest.txt the way the C helper does: two flags (whether the call matches, and whether fnmatch agrees, which is of no interest here), then the text and the pattern, each bare or in quotes.
func parseWildVector(line string) (want bool, text, pattern string, err error) {
	fields := make([]string, 0, 4)
	rest := line
	for len(fields) < 4 {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return false, "", "", &fs.PathError{Op: "parse", Path: line, Err: fs.ErrInvalid}
		}
		if len(fields) >= 2 && strings.ContainsRune("'\"`", rune(rest[0])) {
			end := strings.IndexByte(rest[1:], rest[0])
			if end < 0 {
				return false, "", "", &fs.PathError{Op: "parse", Path: line, Err: fs.ErrInvalid}
			}
			fields = append(fields, rest[1:1+end])
			rest = rest[end+2:]
			continue
		}
		end := strings.IndexAny(rest, " \t")
		if end < 0 {
			end = len(rest)
		}
		fields = append(fields, rest[:end])
		rest = rest[end:]
	}
	return fields[0] == "1", fields[2], fields[3], nil
}

func TestUpstream_Wildmatch_Cases(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		pattern, text string
		want          bool
	}{
		// "!" and "^" both negate a class
		{"[!a]*", "banana", true},
		{"[!a]*", "!bang", true},
		{"[!a]*", "apple", false},
		{"[^a]*", "banana", true},
		{"[^a]*", "apple", false},
		// POSIX classes, alone and among other members
		{"[[:lower:]]a*", "banana", true},
		{"[[:lower:]]a*", "Banana", false},
		{"[[:digit:][:upper:]]x", "Ax", true},
		{"[[:digit:][:upper:]]x", "9x", true},
		{"[[:digit:][:upper:]]x", "ax", false},
		{"[![:digit:]]", "a", true},
		{"[![:digit:]]", "7", false},
		{"[[:alpha:]-]", "-", true},
		// a "]" which comes first is a member, and so is a "[" which opens no class
		{"[]a]", "]", true},
		{"[[:]", ":", true},
		{"[[a]", "[", true},
		// ranges, escapes, and a "-" which ends the class
		{"[a-c]", "b", true},
		{"[a-c]", "d", false},
		{`[\]]`, "]", true},
		{"[a-]", "-", true},
		// slashes: "*" and "?" and classes stop at one, "**" does not
		{"*", "a/b", false},
		{"**", "a/b", true},
		{"a?b", "a/b", false},
		{"a[/]b", "a/b", false},
		{"a*b", "a/b", false},
		{"a**b", "a/b", true},
		// dotfiles are no different from other names
		{"*", ".hidden", true},
		// malformed patterns match nothing
		{"[", "[", false},
		{"[a", "a", false},
		{"[[:nope:]]", "a", false},
		{"[[:alpha:", "a", false},
		{`a\`, "a", false},
		{"[a-", "a", false},
	} {
		if got := wildmatch(tt.pattern, tt.text); got != tt.want {
			t.Errorf("wildmatch(%q, %q) = %v, want %v", tt.pattern, tt.text, got, tt.want)
		}
	}
}

// TestUpstream_Wildmatch_ExpandWildcards checks the places expandWildcards gets its answers from: each component of a pattern is matched against the names in a directory, with the daemon's rules.
func TestUpstream_Wildmatch_ExpandWildcards(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"apple":      {Data: []byte("a")},
		"banana":     {Data: []byte("b")},
		"!bang":      {Data: []byte("!")},
		".hidden":    {Data: []byte("h")},
		"sub/Alpha":  {Data: []byte("1")},
		"sub/beta":   {Data: []byte("2")},
		"sub2/gamma": {Data: []byte("3")},
	}
	for _, tt := range []struct {
		pattern string
		want    []string
	}{
		{"[!a]*", []string{"!bang", ".hidden", "banana", "sub", "sub2"}},
		{"[[:lower:]]a*", []string{"banana"}},
		{"sub*/[[:lower:]]*", []string{"sub/beta", "sub2/gamma"}},
		{"sub/[!A]*", []string{"sub/beta"}},
		// nothing matches, so the pattern stands for itself and is reported as missing
		{"[!a-z]*x", []string{"[!a-z]*x"}},
	} {
		got := expandWildcards(fsys, tt.pattern)
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("expandWildcards(%q) = %q, want %q", tt.pattern, got, tt.want)
		}
	}
}
