# Upstream Test Ports & Release Updates

This is the ledger for upstream rsync regression tests ported into this repo, and the workflow for moving the `.upstream` pin forward.  The rest of the project's durable knowledge lives in `goals.md` (intent), `api-design.md` (exported surface), and `protocol.md` (wire reference).

## Ported regression tests

Each ported upstream testsuite test becomes a self-contained Go test that reproduces the upstream scenario against our own `protocol/` and `Server`/`Client` types -- no Python harness, no external binaries.

**Naming:** `upstream-<upstream-test-name>_test.go` (e.g., `upstream-proto-hlink-gnum_test.go`), where `<upstream-test-name>` is the upstream filename without its `_test.py` suffix.  The name must round-trip: `sed 's/^upstream-//;s/_test\.go$//'` on our file yields the upstream test name.  Skipped tests keep a stub file under the same name whose comment block explains the upstream test and why it does not port.

**Structure per test:** each file opens with a prose comment block (not code) that answers:
- which upstream test this ports (filename + commit or version if relevant)
- what vulnerability or bug the upstream test catches (the *why*)
- what our implementation should do differently or the same (the oracle)

**Selection criteria:** port tests that verify our implementation rejects malformed wire data gracefully or pins a protocol-level behavioral fix.  Skip tests that only exercise C-specific behavior (ASan redzones, `assert()` placement, `pool_alloc` internals) unless the underlying protocol rule is implementation-independent.

**Test mechanics:** tests use in-memory pipes (`net.Pipe()`, or `BufPipe()` where both ends are ours; no TCP sockets, no port management); the driven side is hand-constructed wire bytes (using `protocol/` encoders) or a minimal test struct rather than the full `Client`/`Server` type when only one side is under test; the oracle is behavioral (connection rejected with an error, not a panic; the error names the condition; the implementation stays usable for the next connection).  All ports are `-short` compatible.  Those which put our `Server` on the pipe start it through the helpers in `pipe_test.go` and run in a `testing/synctest` bubble, where a stalled conversation fails at once; the two matcher ports whose oracle is a read deadline stay on the real clock.

**Why this matters:** these tests verify that the Go implementation handles the same malformed-input and pathological-input cases that caused real security bugs in the C rsync.  They are regression tests -- if a future refactor breaks validation or matcher bounds, these catch it.

### Ported

- `proto-hlink-gnum_test.py` -- out-of-range hard-link references must be rejected with a protocol error, not panic/crash.  `protocol.FlistReader` bounds the hlink back-reference against the entries read ("hard-link reference out of range"), refuses references before the list's ndx start (match_gnums's "gnum precedes flist start" refusal, reproduced on the first incremental list), and refuses a reference to an entry which leads no group; a boundary table pins each edge.
- `proto-parent-ndx-empty-dirflist_test.py` -- a "." entry carrying a non-directory mode must be rejected ("rejecting non-directory transfer-root entry").  Driven as a hand-written proto-27 malicious daemon against our Client, whose FlistReader is the recv_file_entry equivalent; the transfer-root guard is the first of upstream's three defense layers.
- `proto-hlink-flag-oob_test.py` -- XMIT_HLINKED without hard-link preservation must be *ignored*, not honored and not fatal: the full-entry layout a non-`-H` daemon would emit still parses and the stream stays in sync (the C out-of-bounds write is an ASan redzone oracle and does not port).
- `checksum-zero-blocklen_test.py` -- sum_head with count>0 and blength=0 must be rejected ("invalid zero block length").  A full proto-27 connection drives a malicious client at our Server's selector loop (upstream's direction is flipped, since we have no client-side sender; the guard sits in the ported read_sum_head, `protocol.ReadSumHead`), plus a table test pinning every read_sum_head guard at the byte level.
- `hashsearch-collision-skip_test.py` -- a weak checksum that collides on tens of thousands of basis blocks must not make the sender's search quadratic (issue #217 / CVE-2026-119741): the ported hashSearch caps the per-offset chain scan and skips the rest of the window after consecutive weak collisions.  A hand-written proto-27 generator offers 40000 blocks that all share the source's weak checksum (a (+1,-2,+1) perturbation preserves the rolling sum), and the oracle is the 10-second read deadline (the unbounded transfer takes minutes) plus byte-exact reconstruction; a positive control confirms the cap does not suppress real matches.
- `hashsearch-dup-chain_test.py` -- valid blocks buried behind more than MAX_CHAIN_LEN *identical* colliding basis blocks must still be matched, not sent literal (issue #1115): the ported hashSearch unlinks, during the walk, any candidate whose strong digest duplicates the one that just failed, so the duplicate run falls out of the chain on the first collision, while blocks pinned in place under --inplace (SUMFLG_SAME_OFFSET) are kept reachable and their surplus duplicates unlinked.  All four cases port (forward layout; multi-group interleaved; pinned block preserved; pinned duplicates unlinked); the oracle is the expected count of literal bytes and byte-exact reconstruction under the 10-second read deadline.
- `aligned_overflow_test.py` -- the --inplace matcher's aligned block index must stay within the basis's block count however far the source runs past it.  Upstream overflows a signed 32-bit index on a source beyond 2 GiB; here a one-block basis and a match far into a 1 MiB source pin the same bound, with both occurrences of the block matched.
- `search-only-held-dirfd_test.py` -- serving a known name must not require permission to list the directories above it: below a mode 0111 directory a known file and a readable subdirectory are served from an `os.DirFS` module, and listing the 0111 directory itself is an error.  The receiving cases have no counterpart.  (A module backed by `os.Root.FS` does require it, as Go's `os.Root` opens each intermediate directory for reading.)
- `relative-source-ancestor_test.py` -- a source reached through a link to a directory, whether an ancestor or the named directory itself, is served, and a link leading out of the confining root (the module) serves nothing.  The local sender's command-line cases (--relative, --files-from, --remove-source-files, link ownership) have no counterpart.
- `proto-sender-selftest_test.py` -- the sender-side self-test becomes the FlistWriter → FlistReader round-trip: well-formed lists parse back with no error across protocol versions, and a hand-crafted XMIT_LONG_NAME + absurd varint name length trips the ported overflow guard (upstream aborts the process; the reader returns a clean error).
- `proto-msg-info-assert_test.py` -- a peer MSG_INFO frame arriving mid-protocol (the upstream test's marker payload) is ignored by the server's mux reader instead of tripping an assert, and the transfer around it completes byte-intact with the server still reusable.

### Skipped (stub file per name, rationale in the file)

- `strict-basis_test.py` -- forged basis-type tokens from a malicious sender must not let a receiver rewrite a destination in place; the Client writes no files and requests no basis
- `xattr-wire-cap_test.py` -- xattr blocks are not part of this library's wire surface (an explicit post-v1 phase); there is no datum length to bound-check
- `malicious-dot-dir-delete-scope_test.py`, `malicious-dot-file-delete-scope_test.py` -- the library has no --delete handling, so the delete-scope precondition has no code path to protect
- `readonly-partial-abort-mode-regression_test.py` -- the behavior under test is receiver-side in-place update with a partial-file cache, neither of which exists
- `proto-cleared-dirflist_test.py`, `proto-subflist-freed_test.py` -- inc_recurse sub-flist lifecycle (markers, per-flist free points, a pooled dir_flist); the reader handles a single flat file list and the C freed-slot state has no Go counterpart
- `proto-cleared-ndx_test.py` -- the "cleared slot" is a C pool artifact (clear_file() in place, F_IS_ACTIVE guard); the flat reader has no inactive state for a transfer ndx to target

### Outside the library's surface (no test or stub)

These exercise parts of rsync which have no counterpart here, with no wire rule of their own to pin.

- Receiving, and what is done to a destination: `append-abort-mid-write`, `basis-xname-traversal`, `daemon-delete-msg-overflow`, `delay-symlinks`, `delay-symlinks-remote`, `hardlinks-emlink-recovery`, `malicious-sender-delete-scope`, `partial-protected-regular-retry-linux`, `preallocate`, `protected-regular`, `search-only-destination`, `symlink-race-dest`, `symlink-unix-perms`, `write-touched-blocks`
- Options which the Server refuses and the Client does not send: `batch-file-symlink`, `daemon-files-from-subdir`, `exclude`, `files-from-leak`, `read-batch-pipe`, `sender-remove-source-secure`
- The daemon as a process (its configuration file, host access rules, listening socket, and log file), which belongs to the caller: `daemon-access-hostname`, `daemon-access-idn`, `daemon-stdin-local-socket`, `daemon-stdin-unix-listener`, `pseudo-paths`, `pseudo-paths-daemon`
- The command-line program, its wrapper scripts, and its build: `contimeout-rsh`, `idn`, `install-strip`, `max-alloc-zero`, `niceness`, `output-control-chars`, `output-options`, `password-file-first-line`, `rrsync-no-overwrite-delay-symlinks`, `rrsync-receiver-file-arg`, `rrsync-root-relative-paths`, `rrsync-userns-procfs`, `rsync-ssl-type-option`, `ssh-basic`

### C-specific, not portable (no test or stub)

- Any test that requires `require_asan()` -- ASan redzones are a C build artifact
- Any test that checks for specific C error messages (e.g., "assert() failed") -- we check behavior, not crash type

## Moving the upstream pin forward

The `.upstream` submodule is pinned to the most recent rsync commit checked for compatibility.  Bumping it to a new release follows this sequence:

1. **Check out and rebuild.**  Update the submodule to the release tag/commit, then rebuild the `rsync` binary at the submodule root with `./configure --disable-md2man --disable-openssl --disable-xxhash --disable-zstd --disable-lz4 --disable-idn && make`.  Confirm `rsync --version` reports the expected protocol version.  (Newer `old_versions` binaries, if any are wanted, are built with `old_versions/build_static.sh <version>`.)  Where the OpenSSL headers are available, leaving out `--disable-openssl` gives a build which offers the SHA digests; the tests which need one skip without it.
2. **Diff the protocol.**  Read the upstream release notes, then the source diff between the old pin and the new one (at least `flist.c`, `io.c`, `compat.c`, `clientserver.c`, `options.c`, `sender.c`, `match.c`, `token.c`, `checksum.c`, `hlink.c`, and `rsync.h`): look for changes to `PROTOCOL_VERSION`, message codes, handshake, argument handling, flist, sum, selector, or stats framing, and to anything we have ported (the matcher above all, whose fixes do not show on the wire).
3. **Update the reference.**  `protocol.md` reads as the current reference.  Re-verify every line citation, in it and in Go comments, with `./upstreams.gawk protocol.md *.go protocol/*.go protocol/mux/*.go`.  The check only proves that a snippet appears on the cited lines, so after moving citations in bulk, read what each one now points at.
4. **Diff the testsuite.**  List new/changed `testsuite/*_test.py` since the old pin, and read each one.  For each, apply the selection criteria above: port it (new `upstream-..._test.go`), skip it (stub file with rationale), list it as outside the library's surface, or classify it C-specific.  A scenario which cannot be reproduced as written (a huge file, a C allocator) may still encode a rule worth pinning at our scale.  A changed test which we have ported or skipped needs its port or rationale revisited.  Update the ledgers in this file.
5. **Bump the implementation.**  Update `protocol.CurrentProtocolVersion` and any version-gated behavior the release changed (message constants in `protocol/mux`, compat flags, digest negotiation), then add the new version to the test matrices (`version_test.go`, the client version tests, the `upstream-*` commit/version references).
6. **Cross-check both directions.**  Run the full suite (`go test -count=1 -timeout 15m ./...`), which includes integration tests pulling with every `old_versions` binary (old rsync as client against our Server) and with our Client against daemons up to the current release -- a protocol regression shows up as one of those, so a green suite is the compatibility claim.  It compares our matcher's literal and matched byte counts with a real daemon's, so a change in upstream's matching shows up there too.
7. **Record the pin.**  The new commit is what the submodule points at; the `upstream-*` test headers cite it.
