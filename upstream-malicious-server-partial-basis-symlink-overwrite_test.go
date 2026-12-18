package rsyncfs

// Skipped port: upstream testsuite test malicious-server-partial-basis-symlink-overwrite_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: a protocol 30 server controls the basis-type byte in its answer to a pulling receiver, and a receiver which updates a partial file in place trusted the whole relative --partial-dir path it was then told of, though its components are the server's to name.  A symbolic link which the server had planted in the destination redirected the open of the basis, and the output, to a file of the client's outside it.
//
// Why it does not port: the damage is to a file which the receiver opens on the strength of a basis token, and the Client opens none.  It asks for whole files with no basis and no partial directory, hands the data to the caller as it arrives, and takes the basis type and name a daemon may follow a selector with (protocol.ReadSelector) only to read them past.  It is the same case as strict-basis, and a receiver which writes would make it the oracle to pin.
