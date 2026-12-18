package rsyncfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestIntegration_ServerMaxBlockLength checks that real clients which can ask for long blocks (those of protocols before 30, with --block-size) are served up to the limit and refused beyond it, by name, whether the limit is set or the default.
func TestIntegration_ServerMaxBlockLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	bin := rsyncBinPaths(t)[0]
	src := t.TempDir()
	content := boundaryFiles()["f262144"]
	writeFiles(t, src, map[string][]byte{"f": content}, time.Unix(2e9, 0))
	// a client with most of the file already has something to ask for blocks of
	basis := map[string][]byte{"f": append(bytes.Clone(content[:200000]), 'x')}

	for _, protocol := range []int{27, 29} {
		peer := rsyncPeer{name: "rsync-protocol-" + strconv.Itoa(protocol), bin: bin, protocol: protocol}
		for _, tt := range []struct {
			name      string
			setting   string // what the server is told, or "" for the default
			blockSize int
			refused   string // in the client's output, or "" if it is served
		}{
			{"as long as the setting", "100000", 100000, ""},
			{"longer than the setting", "99999", 100000, "block length 100000 is longer than this server takes (99999)"},
			{"within the default", "", 1 << 20, ""},
			{"longer than the default", "", 20000000, "block length 20000000 is longer than this server takes (16777216)"},
			{"longer than the default, when set past it", "30000000", 20000000, ""},
		} {
			t.Run(peer.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				dest := t.TempDir()
				writeFiles(t, dest, basis, time.Unix(1e9, 0))
				env := []string{serveDirEnv + "=" + src}
				if tt.setting != "" {
					env = append(env, serveBlockEnv+"="+tt.setting)
				}
				out, err := runClient(t, peer, []string{"-t", "--no-whole-file", "-B" + strconv.Itoa(tt.blockSize), moduleURL("f"), dest + "/"}, env...)
				got, _ := os.ReadFile(filepath.Join(dest, "f"))
				if tt.refused == "" {
					if err != nil || !bytes.Equal(got, content) {
						t.Errorf("exit %d, and the file is %d bytes (want %d, identical):\n%s", exitCode(err), len(got), len(content), out)
					}
					return
				}
				if exitCode(err) <= 0 || !strings.Contains(out, tt.refused) {
					t.Errorf("exit %d, want a refusal saying %q:\n%s", exitCode(err), tt.refused, out)
				}
				if bytes.Equal(got, content) {
					t.Errorf("the file was updated although the block length was refused")
				}
			})
		}
	}
}
