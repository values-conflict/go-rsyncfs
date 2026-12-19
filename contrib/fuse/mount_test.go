package rsyncfuse

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// TestMount is the whole thing: a [rsyncfs.Client] to a [rsyncfs.Server], mounted through the kernel, and read with ordinary system calls.  It needs a FUSE the test may mount, so it skips without one, unless RSYNCFUSE_REQUIRE_MOUNT is set (to not pass by skipping where it is meant to run).
func TestMount(t *testing.T) {
	if testing.Short() {
		t.Skip("mounts a filesystem")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		skipOrFail(t, "no /dev/fuse: %v", err)
	}
	client, _ := newClient(t, testFS())
	mnt := t.TempDir()
	server, err := Mount(mnt, client, &Options{
		DirectMount: true, // fusermount, where that is not allowed or not there
		Logger:      log.New(os.Stderr, "rsyncfuse: ", 0),
	})
	if err != nil {
		skipOrFail(t, "cannot mount: %v", err)
	}
	t.Cleanup(func() {
		done := make(chan error, 1)
		go func() { done <- server.Unmount() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("unmount: %v", err)
			}
		case <-time.After(15 * time.Second):
			// Unmount waits for the server's reads of /dev/fuse to end once the unmount itself has worked, and the filesystem is gone by then whether they do or not, so a test has nothing more to learn by waiting for them
			t.Log("unmount took the filesystem away but the server's reads were not woken")
		}
	})
	if err := server.WaitMount(); err != nil {
		t.Fatalf("wait for the mount: %v", err)
	}

	want := testFS()
	path := func(name string) string { return filepath.Join(mnt, name) }

	t.Run("read", func(t *testing.T) {
		for _, name := range []string{"hello.txt", "empty", "dir/a.txt", "dir/sub/c.txt"} {
			got, err := os.ReadFile(path(name))
			if err != nil || !bytes.Equal(got, want[name].Data) {
				t.Errorf("%s: %q, %v, want %q", name, got, err, want[name].Data)
			}
		}
	})

	t.Run("stat", func(t *testing.T) {
		fi, err := os.Stat(path("hello.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() != 13 || fi.Mode() != 0o644 || fi.ModTime().Unix() != testTime.Unix() {
			t.Errorf("hello.txt: %v %d %v", fi.Mode(), fi.Size(), fi.ModTime())
		}
		if fi, err := os.Stat(path("dir")); err != nil || !fi.IsDir() {
			t.Errorf("dir: %v, %v", fi, err)
		}
		if _, err := os.Stat(path("nonesuch")); !os.IsNotExist(err) {
			t.Errorf("a missing file: %v, want not exist", err)
		}
	})

	t.Run("readdir", func(t *testing.T) {
		entries, err := os.ReadDir(path("many"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 20 {
			t.Fatalf("%d entries, want 20", len(entries))
		}
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
			if fi, err := e.Info(); err != nil || fi.Size() != 1 {
				t.Errorf("%s: %v, %v", e.Name(), fi, err)
			}
		}
		if !slices.IsSorted(names) {
			t.Errorf("not in order: %v", names)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		if got, err := os.Readlink(path("link")); err != nil || got != "hello.txt" {
			t.Errorf("readlink = %q, %v", got, err)
		}
		if fi, err := os.Lstat(path("link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("lstat = %v, %v", fi, err)
		}
		// the kernel follows it, which is the daemon's own file
		if got, err := os.ReadFile(path("link")); err != nil || string(got) != "hello, rsync!" {
			t.Errorf("read through the link = %q, %v", got, err)
		}
	})

	t.Run("big file", func(t *testing.T) {
		got, err := os.ReadFile(path("big.bin"))
		if err != nil || !bytes.Equal(got, want["big.bin"].Data) {
			t.Errorf("read %d bytes of %d, %v", len(got), bigSize, err)
		}
	})

	// pread from many threads is how the kernel's own readahead looks too
	t.Run("random access", func(t *testing.T) {
		f, err := os.Open(path("big.bin"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		data := want["big.bin"].Data

		const readers, reads, size = 8, 16, 100 << 10
		var wg sync.WaitGroup
		errs := make(chan string, readers*reads)
		for i := range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rand.New(rand.NewPCG(uint64(i), 5))
				buf := make([]byte, size)
				for range reads {
					off := r.IntN(len(data) - size)
					if n, err := f.ReadAt(buf, int64(off)); n != size || err != nil || !bytes.Equal(buf, data[off:off+size]) {
						errs <- "a read at an offset gave the wrong data"
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
	})

	t.Run("read only", func(t *testing.T) {
		if f, err := os.OpenFile(path("hello.txt"), os.O_WRONLY, 0); err == nil {
			f.Close()
			t.Error("opened a file for writing")
		}
		if err := os.WriteFile(path("new"), []byte("x"), 0o644); err == nil {
			t.Error("created a file")
		}
		if err := os.Remove(path("hello.txt")); err == nil {
			t.Error("removed a file")
		}
	})

	// not of the whole mount: TestFS reads every file a byte or two at a time (more than once), which costs a request each wherever the kernel does not cache the pages, and that is millions of them for big.bin
	t.Run("fstest", func(t *testing.T) {
		sub, err := fs.Sub(os.DirFS(mnt), "dir")
		if err != nil {
			t.Fatal(err)
		}
		if err := fstest.TestFS(sub, "a.txt", "b.txt", "sub/c.txt"); err != nil {
			t.Error(err)
		}
	})

	t.Run("file read to the end twice", func(t *testing.T) {
		for range 2 {
			f, err := os.Open(path("hello.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(f); err != nil || string(got) != "hello, rsync!" {
				t.Errorf("read = %q, %v", got, err)
			}
			f.Close()
		}
	})
}

// skipOrFail is how a test which needs a mount gives up: it skips, unless it is meant to be running.
func skipOrFail(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("RSYNCFUSE_REQUIRE_MOUNT") != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format+" (set RSYNCFUSE_REQUIRE_MOUNT=1 to fail instead)", args...)
}

// a root which cannot be had is an error of its own and not a failed mount, and nothing is mounted: this needs no FUSE at all
func TestMountRefusesARootWhichCannotBeHad(t *testing.T) {
	_, err := Mount(t.TempDir(), missFS{}, nil)
	if !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "root: ") {
		t.Errorf("got %v, want the root's own error", err)
	}
}
