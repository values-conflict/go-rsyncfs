package rsyncfs

// Skipped port: upstream testsuite test strict-basis_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: a malicious daemon (acting as the sender) answers a pulling receiver's request with forged basis-type tokens naming a partial-dir basis, along with a whole-file checksum which does not match, and so gets the destination file rewritten in place although verification fails.
//
// Why it does not port: the damage is to a destination file chosen by a basis token, and the Client writes no files.  It asks for whole files with no basis, hands their data to the caller as it arrives, and reports a checksum which does not match as a failed read.  A receiver which writes, along with --partial-dir and --inplace on that side, would make this the oracle to pin.
