package rsyncfs

// Port of the upstream testsuite test operator-path-insecure-links-refused_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: --insecure-links is an opt-out of the daemon's symbolic link confinement which only its operator has, as the "insecure links" setting of a module.  A client must never be able to switch it off, so a client which sends it (as a real one can, with --remote-option) is refused outright and the connection ends.
//
// Our implementation: the Server works from an allowlist of what a client may ask for, and anything it does not know by name is refused with a message naming it (request.parseLong in server-request.go and refuse in server-send.go).  Confinement of what clients ask for is not an option at all (resolve in paths.go), so there is nothing for the flag to unlock.
//
// Oracle: a real client lists a module without trouble, and then, with -M--insecure-links, is refused with a message which names the option and an exit status which is not success.  The option is a protocol 30 one, so this runs with the current client only.

import (
	"strings"
	"testing"
	"time"
)

func TestUpstream_OperatorPathInsecureLinksRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	peer := rsyncPeer{name: "rsync", bin: rsyncBinPaths(t)[0]}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"f": []byte("data\n")}, time.Unix(1e9, 0))

	if out, err := pullFromServer(t, peer, src, testAuth{}, "--list-only", moduleURL("")); err != nil || !strings.Contains(out, " f\n") {
		t.Fatalf("the control listing failed: %v\n%s", err, out)
	}
	out, err := pullFromServer(t, peer, src, testAuth{}, "-M--insecure-links", "--list-only", moduleURL(""))
	if exitCode(err) <= 0 || !strings.Contains(out, "insecure-links") {
		t.Errorf("a client which sent --insecure-links got exit %d and:\n%s", exitCode(err), out)
	}
}
