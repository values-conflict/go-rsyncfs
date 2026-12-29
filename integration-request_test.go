package rsyncfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// requestFixture is the module served in the request tests.  Everything has an old modification time, so that a preserved time is distinguishable from a fresh one.
func requestFixture(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	// three directories with names of 175 bytes, so that the names beneath them are past what a list entry can share with the one before it
	longNames := strings.Join([]string{"names", strings.Repeat("d", 175), strings.Repeat("e", 175), strings.Repeat("f", 175), "leaf"}, "/")
	writeFiles(t, src, map[string][]byte{
		longNames:           []byte("deep\n"),
		"hello.txt":         []byte("hello\n"),
		"with space":        []byte("spaced\n"),
		"sub/inner.txt":     []byte("inner\n"),
		"sub/deep/leaf.txt": []byte("leaf\n"),
		"sue/other":         []byte("other\n"),
		".hidden":           []byte("hidden\n"),
		"big":               boundaryFiles()["f262144"],
	}, old)
	for name, target := range map[string]string{"link": "hello.txt", "dirlink": "sub"} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	if err := os.Chmod(filepath.Join(src, "hello.txt"), 0o755|os.ModeSetgid); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// hard links: across directories, within one, between symbolic links, and to a name outside the module
	outside := t.TempDir()
	writeFiles(t, outside, map[string][]byte{"elsewhere": []byte("elsewhere\n")}, old)
	for name, first := range map[string]string{
		"sub/hello-again": filepath.Join(src, "hello.txt"),
		"sub/leaf-again":  filepath.Join(src, "sub/deep/leaf.txt"),
		"sub/leaf-thrice": filepath.Join(src, "sub/deep/leaf.txt"),
		"sue/link-again":  filepath.Join(src, "link"),
		"lonely":          filepath.Join(outside, "elsewhere"),
	} {
		if err := os.Link(first, filepath.Join(src, name)); err != nil {
			t.Fatalf("link: %v", err)
		}
	}
	for _, dir := range []string{"sub/deep", "sub", "sue", "."} {
		if err := os.Chtimes(filepath.Join(src, dir), old, old); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	return src
}

// snapshot describes the tree under dir, one line per entry, naming for a hard link the first name of its file.  Modification times are only recorded when old, since anything recent was not preserved.
func snapshot(t *testing.T, dir string) []string {
	t.Helper()
	var (
		lines []string
		names []string // of the files met so far, alongside their infos
		infos []fs.FileInfo
	)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		line := fmt.Sprintf("%q %v", rel, info.Mode())
		if rel == "." {
			return nil
		}
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %d %x", len(data), sha(data))
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			line += " -> " + target
		}
		if info.Mode()&fs.ModeSymlink == 0 && info.ModTime().Year() < 2005 {
			line += " " + info.ModTime().UTC().Format(time.RFC3339)
		}
		if !info.IsDir() {
			if i := slices.IndexFunc(infos, func(other fs.FileInfo) bool { return os.SameFile(other, info) }); i >= 0 {
				line += fmt.Sprintf(" = %q", names[i])
			}
			names, infos = append(names, rel), append(infos, info)
		}
		lines = append(lines, line)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return lines
}

// pullFromReference runs the real client peer against the current real daemon, for comparison with [pullFromServer].
func pullFromReference(t *testing.T, peer rsyncPeer, daemon, config string, args ...string) (string, error) {
	t.Helper()
	return runClient(t, peer, args, bridgeDaemonEnv+"="+daemon, bridgeConfigEnv+"="+config)
}

func exitCode(err error) int {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return -1
}

// oldClientRemark is what a real daemon adds to the output of a client speaking a very old protocol.
const oldClientRemark = "Client is very old version of rsync, upgrade recommended.\n"

// sortedLines is the lines of a client's output without regard to their order, which follows the timing of what it does.
func sortedLines(out string) []string {
	lines := strings.Split(out, "\n")
	slices.Sort(lines)
	return lines
}

// TestIntegration_RsyncClientRequests compares our Server with a real daemon serving the same directory, over the ways a client can ask for things: every one must end with the same exit status and the same files.
func TestIntegration_RsyncClientRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	reference := rsyncBinPaths(t)[0]
	src := requestFixture(t)
	config := writeDaemonConfig(t, src)

	type request struct {
		name    string
		options []string
		paths   []string
		basis   map[string][]byte // files already at the destination
		since   int               // the oldest client protocol the request is meaningful for
		exit    int               // the status a real daemon gives
		cannot  []string          // clients which cannot make this request at all
		says    bool              // the client's output must be the same too
	}
	root := []string{""}
	old := []string{"rsync_2.6.0"} // predates the option, or naming several rsync:// sources
	// predate --ignore-missing-args and --old-dirs, which both came with 3.1.0
	before31 := []string{"rsync_2.6.0", "rsync_3.0.0"}
	requests := []request{
		{name: "archive", options: []string{"-a"}, paths: root},
		{name: "directory contents", options: []string{"-a"}, paths: []string{"sub/"}},
		{name: "directory", options: []string{"-a"}, paths: []string{"sub"}},
		{name: "nested directory", options: []string{"-a"}, paths: []string{"sub/deep"}},
		{name: "file", options: []string{"-a"}, paths: []string{"hello.txt"}},
		{name: "nested file", options: []string{"-a"}, paths: []string{"sub/deep/leaf.txt"}},
		{name: "long directory names", options: []string{"-a"}, paths: []string{"names/"}},
		{name: "several sources", options: []string{"-a"}, paths: []string{"hello.txt", "sub", "sue/other"}, cannot: old},
		{name: "overlapping sources", options: []string{"-a"}, paths: []string{"sub/", "sub/inner.txt"}, cannot: old},
		{name: "wildcard", options: []string{"-a"}, paths: []string{"su*"}},
		{name: "bare wildcard", options: []string{"-a"}, paths: []string{"*"}},
		{name: "wildcard within a directory", options: []string{"-a"}, paths: []string{"sub/*.txt"}},
		{name: "wildcard with a negated class", options: []string{"-a"}, paths: []string{"[!s]*"}},
		{name: "wildcard with a POSIX class", options: []string{"-a"}, paths: []string{"[[:lower:]]u?"}},
		{name: "wildcard matching nothing", options: []string{"-a"}, paths: []string{"zz*"}, exit: 23},
		{name: "name with a space", options: []string{"-a"}, paths: []string{"with space"}},
		{name: "protected arguments", options: []string{"-a", "-s"}, paths: []string{"with space"}, since: 30, cannot: []string{"rsync_3.0.0" /* segfaults */}},
		{name: "missing path", options: []string{"-a"}, paths: []string{"nope"}, exit: 23},
		{name: "missing among present", options: []string{"-a"}, paths: []string{"nope", "hello.txt"}, exit: 23},
		// quoted in the complaint, the name is longer than a client reads, and a daemon cuts the message short; rsync 2.6.0 hangs on an argument this long even against the real daemon
		{name: "missing path with a very long name", options: []string{"-a"}, paths: []string{strings.Repeat("\x01", 1500)}, exit: 23, cannot: old},
		// with --ignore-missing-args a name which is missing from a directory which is there is skipped without a word, and one which is missing from a directory which is not (or is a directory which is not) is the failure to change into that directory, for which the daemon gives 23 and goes on to the next name
		{name: "ignored missing path", options: []string{"-a", "--ignore-missing-args"}, paths: []string{"nope", "hello.txt"}, cannot: before31},
		{name: "ignored missing path in a directory", options: []string{"-a", "--ignore-missing-args"}, paths: []string{"sub/nope", "hello.txt"}, cannot: before31},
		{name: "ignored missing path in a missing directory", options: []string{"-a", "--ignore-missing-args"}, paths: []string{"nope/inner.txt", "hello.txt"}, exit: 23, cannot: before31},
		{name: "ignored missing directory", options: []string{"-a", "--ignore-missing-args"}, paths: []string{"nope/", "hello.txt"}, exit: 23, cannot: before31},
		{name: "ignored missing path alone", options: []string{"-a", "--ignore-missing-args"}, paths: []string{"nope"}, cannot: before31},
		{name: "path through a link", options: []string{"-a"}, paths: []string{"dirlink/inner.txt"}},
		{name: "link to a directory", options: []string{"-a"}, paths: []string{"dirlink"}},
		{name: "contents through a link", options: []string{"-a"}, paths: []string{"dirlink/"}},
		{name: "path above the module", options: []string{"-a"}, paths: []string{"../../sub/inner.txt"}},
		{name: "no recursion", options: []string{"-t"}, paths: root},
		{name: "directories without recursion", options: []string{"-dt"}, paths: root, cannot: old},
		// asks for recursion together with the rule "- /*/*", which is how clients before -d listed one level
		{name: "old-style directories", options: []string{"--old-dirs", "-t"}, paths: root, cannot: before31},
		{name: "recursion only", options: []string{"-r"}, paths: root},
		{name: "recursion and times", options: []string{"-rt"}, paths: root},
		{name: "links without owners", options: []string{"-rlpt"}, paths: root},
		{name: "numeric ids", options: []string{"-a", "--numeric-ids"}, paths: root},
		{name: "hard links", options: []string{"-aH"}, paths: root},
		{name: "hard links within a directory", options: []string{"-aH"}, paths: []string{"sub/"}},
		{name: "hard links across sources", options: []string{"-aH"}, paths: []string{"hello.txt", "sub"}, cannot: old},
		{name: "hard link named twice", options: []string{"-aH"}, paths: []string{"sub/", "sub/leaf-again"}, cannot: old},
		{name: "hard links over separate copies", options: []string{"-aH"}, paths: root, basis: map[string][]byte{"hello.txt": []byte("hello\n"), "sub/hello-again": []byte("stale\n"), "sub/leaf-thrice": []byte("leaf\n")}},
		// a client reports the names it links to one it has, and tells the daemon of them; without --no-inc-recursive the real daemon would list in pieces, and the client report in another order
		{name: "hard links itemized", options: []string{"-aHi", "--no-inc-recursive"}, paths: root, says: true, cannot: old},
		{name: "dry run", options: []string{"-an"}, paths: root},
		{name: "delete", options: []string{"-a", "--delete"}, paths: root, basis: map[string][]byte{"extra": []byte("x"), "sub/extra": []byte("y")}},
		{name: "in place", options: []string{"-a", "--inplace", "--no-whole-file"}, paths: []string{"big"}, basis: map[string][]byte{"big": append([]byte("shifted forward"), boundaryFiles()["f262144"]...)}, cannot: old},
		{name: "in place, shifted back", options: []string{"-a", "--inplace", "--no-whole-file"}, paths: []string{"big"}, basis: map[string][]byte{"big": boundaryFiles()["f262144"][5000:]}, cannot: old},
		{name: "checksum seed", options: []string{"-a", "--checksum-seed=12345", "--no-whole-file"}, paths: []string{"big"}, basis: map[string][]byte{"big": boundaryFiles()["f262144"][5000:]}, cannot: old},
		{name: "assorted harmless options", options: []string{"-avi", "--partial", "--timeout=20", "--bwlimit=100000", "--size-only", "--safe-links", "-B2048", "--no-whole-file"}, paths: root, cannot: old},
	}

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			version := peer.protocol
			if version == 0 {
				version, _ = daemonProtoVersionFor(t, peer.bin)
			}
			for _, req := range requests {
				if version < req.since || slices.Contains(req.cannot, peer.name) {
					continue
				}
				t.Run(req.name, func(t *testing.T) {
					run := func(pull func(args ...string) (string, error)) (int, []string, string) {
						dest := t.TempDir()
						writeFiles(t, dest, req.basis, time.Unix(1e8, 0))
						args := slices.Clone(req.options)
						for _, p := range req.paths {
							args = append(args, moduleURL(p))
						}
						out, err := pull(append(args, dest+"/")...)
						return exitCode(err), snapshot(t, dest), out
					}
					wantCode, wantTree, wantOut := run(func(args ...string) (string, error) {
						return pullFromReference(t, peer, reference, config, args...)
					})
					// two identical failures would otherwise pass for agreement
					if wantCode != req.exit {
						t.Fatalf("the real daemon gave exit %d, expected %d:\n%s", wantCode, req.exit, wantOut)
					}
					gotCode, gotTree, gotOut := run(func(args ...string) (string, error) {
						return pullFromServer(t, peer, src, testAuth{}, args...)
					})
					if gotCode != wantCode || !slices.Equal(gotTree, wantTree) || req.says && !slices.Equal(sortedLines(gotOut), sortedLines(strings.ReplaceAll(wantOut, oldClientRemark, ""))) {
						t.Errorf("exit %d, tree:\n\t%s\nwant exit %d, tree:\n\t%s\nour output:\n%s\nreference output:\n%s", gotCode, strings.Join(gotTree, "\n\t"), wantCode, strings.Join(wantTree, "\n\t"), gotOut, wantOut)
					}
				})
			}

			t.Run("listing", func(t *testing.T) {
				// a source with no destination is a listing; --list-only (unknown to the oldest client) says so explicitly
				flags := []string{"--list-only"}
				if peer.name == "rsync_2.6.0" {
					flags = nil
				}
				for _, p := range []string{"", "sub/", "sub", "hello.txt"} {
					want, wantErr := pullFromReference(t, peer, reference, config, append(flags, moduleURL(p))...)
					if wantErr != nil {
						t.Fatalf("the real daemon refused to list %q: %v\n%s", p, wantErr, want)
					}
					got, gotErr := pullFromServer(t, peer, src, testAuth{}, append(slices.Clone(flags), moduleURL(p))...)
					// the real daemon also remarks on very old clients
					want = strings.ReplaceAll(want, oldClientRemark, "")
					if got != want || exitCode(gotErr) != exitCode(wantErr) {
						t.Errorf("listing %q: exit %d:\n%s\nwant exit %d:\n%s", p, exitCode(gotErr), got, exitCode(wantErr), want)
					}
				}
			})

			// what we cannot do must be refused promptly and by name, never half done
			for _, refused := range []struct{ name, option, mention string }{
				{"compression", "-z", "compress"},
				{"checksum mode", "-c", "-c"},
				{"filter rules", "--exclude=big", "filter"},
				{"relative paths", "-R", "-R"},
				{"following links", "-L", "-L"},
			} {
				t.Run("refuses "+refused.name, func(t *testing.T) {
					dest := t.TempDir()
					out, err := pullFromServer(t, peer, src, testAuth{}, "-a", refused.option, moduleURL(""), dest+"/")
					if exitCode(err) <= 0 || !strings.Contains(out, refused.mention) {
						t.Errorf("exit %d, want a refusal mentioning %q:\n%s", exitCode(err), refused.mention, out)
					}
					if tree := snapshot(t, dest); len(tree) != 0 {
						t.Errorf("a refused request left %v behind", tree)
					}
				})
			}

			t.Run("refuses a push", func(t *testing.T) {
				from := t.TempDir()
				writeFiles(t, from, map[string][]byte{"pushed": []byte("x")}, time.Unix(1e9, 0))
				out, err := pullFromServer(t, peer, src, testAuth{}, "-a", from+"/", moduleURL(""))
				if exitCode(err) <= 0 || !strings.Contains(out, "read only") && !strings.Contains(out, "not supported") {
					t.Errorf("exit %d, want a refusal:\n%s", exitCode(err), out)
				}
			})
		})
	}
}
