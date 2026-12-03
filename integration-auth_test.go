package rsyncfs

import (
	"io"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// TestIntegration_RsyncClientAuth authenticates every real client and protocol version against our Server.
func TestIntegration_RsyncClientAuth(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			src := t.TempDir()
			writeFiles(t, src, map[string][]byte{"secret": []byte("for your eyes only")}, time.Unix(1e9, 0))

			out, err := pullFromServer(t, peer, src, testAuth{server: "sekrit", client: "sekrit"}, "-a", moduleURL(""), t.TempDir()+"/")
			if err != nil {
				t.Fatalf("right password: %v\n%s", err, out)
			}
			out, err = pullFromServer(t, peer, src, testAuth{server: "sekrit", client: "guess"}, "-a", moduleURL(""), t.TempDir()+"/")
			if err == nil || !strings.Contains(out, "@ERROR") {
				t.Errorf("wrong password: error %v, want a refusal\n%s", err, out)
			}
		})
	}
}

// TestIntegration_ClientAuth authenticates our Client against every real daemon and, with the current build, at every protocol version.
func TestIntegration_ClientAuth(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			src := t.TempDir()
			content := []byte("for your eyes only")
			writeFiles(t, src, map[string][]byte{"secret": content}, time.Unix(1e9, 0))
			secrets := t.TempDir() + "/secrets"
			writeFiles(t, "/", map[string][]byte{secrets: []byte(testUser + ":sekrit\n")}, time.Unix(1e9, 0))
			config := writeDaemonConfig(t, src, "auth users = "+testUser, "secrets file = "+secrets, "strict modes = no")

			read := func(password string) ([]byte, error) {
				c := &Client{
					Module:       testModule,
					Greeting:     protocol.Greeting{Version: peer.protocol},
					AuthUser:     testUser,
					AuthResponse: PasswordAuth(password),
					Dial:         socketDaemon(t, peer.bin, config),
				}
				return fs.ReadFile(c, "secret")
			}
			got, err := read("sekrit")
			if err != nil || string(got) != string(content) {
				t.Errorf("right password at protocol %s: read %q, %v", strconv.Itoa(peer.protocol), got, err)
			}
			if _, err := read("guess"); err == nil || err == io.EOF {
				t.Errorf("wrong password: error %v, want a refusal", err)
			}
		})
	}
}
