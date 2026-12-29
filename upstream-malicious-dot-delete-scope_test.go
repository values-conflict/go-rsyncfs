package rsyncfs

// Skipped port: upstream testsuite test protocol/malicious-dot-delete-scope.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: a malicious pull server encodes the synthetic "." entry as a top-level content directory, with --delete, which makes the generator run delete_in_dir(".") and sweep receiver-owned siblings outside the requested scope; and, as a second case, as a file, with --force.  The defense is the same in both: the receiver's delete scoping (delete.c / generator.c) must not let a synthetic "." entry enlarge the delete set.
//
// Why it does not port: this library has no --delete handling at all.  The Server is read-only (it sends file lists and answers delta requests; nothing in the transfer phase deletes local state), and the Client is an io/fs.FS with no delete operations -- the attack's precondition (a generator that runs delete_in_dir on the transfer root) has no code path to protect.  A "." entry which is a file is also refused by the Client's transfer-root guard, which upstream-protocol-refusals_test.go pins.  When write/delete support arrives, the delete scope rules need porting, and this is the test that should come with them.
