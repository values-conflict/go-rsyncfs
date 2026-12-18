package rsyncfs

import (
	"testing"
	"testing/fstest"
)

func TestNewServer(t *testing.T) {
	t.Run("empty modules", func(t *testing.T) {
		s, err := NewServer()
		if err != nil {
			t.Fatalf("NewServer() returned error: %v", err)
		}
		if s == nil {
			t.Fatal("NewServer() returned nil server")
		}
		if len(s.modules) != 0 {
			t.Errorf("expected 0 modules, got %d", len(s.modules))
		}
	})

	t.Run("single module", func(t *testing.T) {
		m := &ServerModule{
			Name:    "testmod",
			Comment: "a test module",
			FS:      fstest.MapFS{"file": {Data: []byte("hello")}},
		}
		s, err := NewServer(m)
		if err != nil {
			t.Fatalf("NewServer() returned error: %v", err)
		}
		if len(s.modules) != 1 {
			t.Fatalf("expected 1 module, got %d", len(s.modules))
		}
		if s.module("testmod") != m {
			t.Error("module not stored correctly")
		}
	})

	t.Run("multiple modules", func(t *testing.T) {
		m1 := &ServerModule{Name: "alpha", FS: fstest.MapFS{}}
		m2 := &ServerModule{Name: "beta", FS: fstest.MapFS{}}
		m3 := &ServerModule{Name: "gamma", FS: fstest.MapFS{}}

		s, err := NewServer(m1, m2, m3)
		if err != nil {
			t.Fatalf("NewServer() returned error: %v", err)
		}
		if len(s.modules) != 3 {
			t.Fatalf("expected 3 modules, got %d", len(s.modules))
		}
		for name, want := range map[string]*ServerModule{
			"alpha": m1, "beta": m2, "gamma": m3,
		} {
			if got := s.module(name); got != want {
				t.Errorf("modules[%q] = %p, want %p", name, got, want)
			}
		}
	})

	t.Run("duplicate module name", func(t *testing.T) {
		m1 := &ServerModule{Name: "dup", FS: fstest.MapFS{}}
		m2 := &ServerModule{Name: "dup", FS: fstest.MapFS{}}

		_, err := NewServer(m1, m2)
		if err == nil {
			t.Fatal("expected error for duplicate module name, got nil")
		}
		if got := err.Error(); got != `duplicate module name "dup"` {
			t.Errorf("error = %q, want %q", got, `duplicate module name "dup"`)
		}
	})

	t.Run("duplicate in middle of list", func(t *testing.T) {
		_, err := NewServer(
			&ServerModule{Name: "a", FS: fstest.MapFS{}},
			&ServerModule{Name: "b", FS: fstest.MapFS{}},
			&ServerModule{Name: "a", FS: fstest.MapFS{}},
		)
		if err == nil {
			t.Fatal("expected error for duplicate module name, got nil")
		}
	})
}

// TestNewServerRejectsUnusableModules checks that a module name has to survive a line-based request and a tab-separated listing.
func TestNewServerRejectsUnusableModules(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a\tb", "a\nb", "#list", "@RSYNCD: OK"} {
		if _, err := NewServer(&ServerModule{Name: name, FS: fstest.MapFS{}}); err == nil {
			t.Errorf("module name %q accepted", name)
		}
	}
	if _, err := NewServer(&ServerModule{Name: "empty"}); err == nil {
		t.Error("module without a filesystem accepted")
	}
}

func TestServerGreetingDefaults(t *testing.T) {
	s, err := NewServer()
	if err != nil {
		t.Fatalf("NewServer() returned error: %v", err)
	}
	// zero-value Greeting should have zero values before ApplyDefaults
	if s.Greeting.Version != 0 {
		t.Errorf("Greeting.Version = %d, want 0", s.Greeting.Version)
	}
	if len(s.Greeting.Digests) != 0 {
		t.Errorf("Greeting.Digests = %v, want nil", s.Greeting.Digests)
	}
}

// TestNewServerRefusesWhatBreaksTheListing checks the module settings which would put something other than a module on a line of the "#list" answer, or make no sense to put there at all.
func TestNewServerRefusesWhatBreaksTheListing(t *testing.T) {
	t.Parallel()
	t.Run("nil module", func(t *testing.T) {
		if _, err := NewServer(&ServerModule{Name: "ok", FS: fstest.MapFS{}}, nil); err == nil {
			t.Fatal("NewServer accepted a nil module")
		}
	})
	for name, comment := range map[string]string{
		"newline":         "first line\n@RSYNCD: EXIT\nfake\tmodule",
		"carriage return": "line\rbreak",
		"NUL":             "cut\x00short",
	} {
		t.Run("comment with a "+name, func(t *testing.T) {
			if _, err := NewServer(&ServerModule{Name: "m", Comment: comment, FS: fstest.MapFS{}}); err == nil {
				t.Fatalf("NewServer accepted the comment %q", comment)
			}
		})
	}
	// what a comment may hold besides words: a tab (the line is cut at its first one) and text which is not ASCII
	if _, err := NewServer(&ServerModule{Name: "m", Comment: "café\tcomment: 100% \"quoted\"", FS: fstest.MapFS{}}); err != nil {
		t.Errorf("NewServer refused an ordinary comment: %v", err)
	}
}
