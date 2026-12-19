package main

import (
	"strings"
	"testing"
)

func TestParseTarget(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want target
	}{
		{"a module", "rsync://example.org/data", target{addr: "example.org:873", module: "data"}},
		{"a trailing slash", "rsync://example.org/data/", target{addr: "example.org:873", module: "data"}},
		{"all the modules", "rsync://example.org", target{addr: "example.org:873"}},
		{"a port", "rsync://example.org:8730/data", target{addr: "example.org:8730", module: "data"}},
		{"a user", "rsync://bob@example.org/data", target{addr: "example.org:873", user: "bob", module: "data"}},
		{"an address", "rsync://[::1]:8730/data", target{addr: "[::1]:8730", module: "data"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTarget(tt.raw)
			if err != nil || got != tt.want {
				t.Errorf("parseTarget(%q) = %+v, %v, want %+v", tt.raw, got, err, tt.want)
			}
		})
	}
}

func TestParseTargetRefuses(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{"another scheme", "http://example.org/data"},
		{"no scheme", "example.org/data"},
		{"no host", "rsync:///data"},
		{"a password", "rsync://bob:secret@example.org/data"},
		{"a path in a module", "rsync://example.org/data/sub/dir"},
		{"nonsense", "rsync://exa mple.org/data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := parseTarget(tt.raw); err == nil {
				t.Errorf("parseTarget(%q) = %+v, want an error", tt.raw, got)
			}
		})
	}
}

// a daemon which cannot be reached is told plainly, before there is any mount to fail inside of (so this needs no FUSE), whether it is a module which is wanted or all of them
func TestRunUnreachableDaemon(t *testing.T) {
	for _, url := range []string{"rsync://127.0.0.1:1/data", "rsync://127.0.0.1:1"} {
		t.Run(url, func(t *testing.T) {
			err := run([]string{url, t.TempDir()}, "")
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("got %v, want the daemon's refusal", err)
			}
			if err != nil && strings.Contains(err.Error(), "mount(2)") {
				t.Errorf("got %v, which went as far as mounting", err)
			}
		})
	}
}
