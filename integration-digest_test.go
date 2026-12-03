package rsyncfs

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// versionList returns the entries of one of the lists "rsync --version" prints, such as "Checksum list".
func versionList(t *testing.T, bin, name string) []string {
	t.Helper()
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		t.Fatalf("%s --version: %v", bin, err)
	}
	lines := strings.Split(string(out), "\n")
	if i := slices.Index(lines, name+":"); i >= 0 && i+1 < len(lines) {
		return strings.Fields(lines[i+1])
	}
	return nil
}

// peersOffering returns the peers whose named list holds want, skipping the test when there are none.  Only builds with OpenSSL offer the SHA digests.
func peersOffering(t *testing.T, name, want string) []rsyncPeer {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	peers := slices.DeleteFunc(rsyncPeers(t), func(p rsyncPeer) bool { return !slices.Contains(versionList(t, p.bin, name), want) })
	if len(peers) == 0 {
		t.Skipf("no rsync here offers %q (see upstream-ports.md for building one which does)", want)
	}
	return peers
}

// TestIntegration_ClientAuthDigests authenticates our Client with each digest to a real daemon which insists on at least that one.
func TestIntegration_ClientAuthDigests(t *testing.T) {
	for _, peer := range peersOffering(t, "Daemon auth list", "sha512") {
		for _, digest := range versionList(t, peer.bin, "Daemon auth list") {
			t.Run(peer.name+" "+digest, func(t *testing.T) {
				t.Parallel()
				src := t.TempDir()
				writeFiles(t, src, map[string][]byte{"secret": []byte("for your eyes only")}, time.Unix(1e9, 0))
				secrets := filepath.Join(t.TempDir(), "secrets")
				if err := os.WriteFile(secrets, []byte(testUser+":sekrit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				config := writeDaemonConfig(t, src, "auth users = "+testUser, "secrets file = "+secrets, "strict modes = no", "auth digest = "+digest)
				var used string
				c := &Client{
					Module:   testModule,
					Greeting: protocol.Greeting{Version: peer.protocol, Digests: []string{digest}},
					AuthUser: testUser,
					AuthResponse: func(d, challenge string) ([]byte, error) {
						used = d
						return PasswordAuth("sekrit")(d, challenge)
					},
					Dial: socketDaemon(t, peer.bin, config),
				}
				if got, err := fs.ReadFile(c, "secret"); err != nil || used != digest {
					t.Errorf("ReadFile = %q, %v, having authenticated with %q", got, err, used)
				}
				// the daemon's minimum is not just decoration
				if digest != "md4" {
					c.Greeting.Digests = []string{"md4"}
					if _, err := fs.ReadFile(c, "secret"); err == nil || !strings.Contains(err.Error(), "auth failed") {
						t.Errorf("ReadFile with only md4 = %v, want a refusal", err)
					}
				}
			})
		}
	}
}

// TestIntegration_RsyncClientAuthDigests authenticates a real client to our Server, which sees to it that the digest is the expected one.
func TestIntegration_RsyncClientAuthDigests(t *testing.T) {
	for _, peer := range peersOffering(t, "Daemon auth list", "sha512") {
		// offering everything, the client should choose the strongest
		cases := map[string][]string{"by default": {"sha512"}}
		for _, digest := range versionList(t, peer.bin, "Daemon auth list") {
			cases["offered only "+digest] = []string{digest, serveOfferEnv + "=" + digest}
		}
		for name, tc := range cases {
			t.Run(peer.name+" "+name, func(t *testing.T) {
				t.Parallel()
				src := t.TempDir()
				writeFiles(t, src, map[string][]byte{"secret": []byte("for your eyes only")}, time.Unix(1e9, 0))
				env := append([]string{serveDirEnv + "=" + src, servePasswordEnv + "=sekrit", "RSYNC_PASSWORD=sekrit", serveDigestEnv + "=" + tc[0]}, tc[1:]...)
				dest := t.TempDir()
				out, err := runClient(t, peer, []string{"-a", moduleURL(""), dest + "/"}, env...)
				if err != nil || strings.Contains(out, serveErrorPrefix) {
					t.Fatalf("pull: %v\n%s", err, out)
				}
				if got, err := os.ReadFile(filepath.Join(dest, "secret")); err != nil || string(got) != "for your eyes only" {
					t.Errorf("pulled %q, %v", got, err)
				}
			})
		}
	}
}

// sha1Peers are those which can be told to negotiate SHA-1 for transfers, which takes protocol 30.
func sha1Peers(t *testing.T) []rsyncPeer {
	t.Helper()
	return slices.DeleteFunc(peersOffering(t, "Checksum list", "sha1"), func(p rsyncPeer) bool { return p.protocol != 0 && p.protocol < 30 })
}

// TestIntegration_RsyncClientSHA1 has a real client which only offers SHA-1 pull from our Server, both whole files and deltas.
func TestIntegration_RsyncClientSHA1(t *testing.T) {
	for _, peer := range sha1Peers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			src, dest := t.TempDir(), t.TempDir()
			files := boundaryFiles()
			writeFiles(t, src, files, time.Unix(1e9, 0))
			stale := bytes.Clone(files["f262144"])
			stale[100000] ^= 1
			writeFiles(t, dest, map[string][]byte{"f262144": stale}, time.Unix(9e8, 0))

			out, err := runClient(t, peer, []string{"-a", "--no-whole-file", "--stats", "--debug=nstr", moduleURL(""), dest + "/"}, serveDirEnv+"="+src, "RSYNC_CHECKSUM_LIST=sha1")
			if err != nil || strings.Contains(out, serveErrorPrefix) || !strings.Contains(out, "negotiated checksum: sha1") {
				t.Fatalf("pull: %v\n%s", err, out)
			}
			if _, matched := transferStats(t, out); matched < 250000 {
				t.Errorf("only %d bytes were matched against the stale copy", matched)
			}
			for name, want := range files {
				if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: %d bytes, %v", name, len(got), err)
				}
			}
		})
	}
}

// TestIntegration_ClientSHA1 reads from a real daemon which only offers SHA-1, including a file list carrying whole-file checksums.
func TestIntegration_ClientSHA1(t *testing.T) {
	peers := sha1Peers(t)
	t.Setenv("RSYNC_CHECKSUM_LIST", "sha1") // the daemons inherit it
	src := t.TempDir()
	files := boundaryFiles()
	writeFiles(t, src, files, time.Unix(1e9, 0))
	config := writeDaemonConfig(t, src)
	for _, peer := range peers {
		t.Run(peer.name, func(t *testing.T) {
			dial := socketDaemon(t, peer.bin, config)
			c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: dial}
			for name, want := range files {
				if got, err := fs.ReadFile(c, name); err != nil || !bytes.Equal(got, want) {
					t.Errorf("ReadFile(%s) = %d bytes, %v", name, len(got), err)
				}
			}

			// the Client never asks for checksums in the file list, so ask on its behalf
			c.Dial = func(module string) (io.ReadWriteCloser, error) {
				conn, err := dial(module)
				if err != nil {
					return nil, err
				}
				return askHardlinks{conn}, nil
			}
			s, err := c.connect(query{path: ".", contents: true})
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer s.close()
			if s.checksum != "sha1" {
				t.Fatalf("negotiated %q", s.checksum)
			}
			fr := protocol.NewFlistReader(s.in, s.version, s.varintFlist)
			fr.SetAlwaysChecksum(true)
			fr.SetChecksumDigest(s.checksum)
			checked := 0
			for {
				e, err := fr.ReadEntry()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("read file list: %v", s.mr.WithXferDiags(err))
				}
				if want, ok := files[e.Name]; ok {
					checked++
					if sum := protocol.FileChecksum(want, "sha1", s.version, 0); !bytes.Equal(e.Checksum, sum) {
						t.Errorf("%s checksum = %x, want %x", e.Name, e.Checksum, sum)
					}
				}
			}
			if checked != len(files) {
				t.Errorf("checked %d of %d files", checked, len(files))
			}
		})
	}
}
