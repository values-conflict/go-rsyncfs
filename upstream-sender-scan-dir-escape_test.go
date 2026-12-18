package rsyncfs

// Skipped port: upstream testsuite test sender-scan-dir-escape_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: the sender lists a directory by opening its whole path, so a parent component which a hostile user flips to a link out of the transfer's root between the scan of the directory above and the opening of this one makes it list, and copy the entries of, a directory outside.  A link which is static is noticed and sent as a link, so the escape needs the race, which the test runs a flipper process for.
//
// Why it does not port: as for sender-readlink-atfd, the race is the filesystem's to defend.  The Server never descends into a link when it lists (addContents in server-flist.go looks at what each entry is before it recurses, and sends a link as one), and a path it is asked for is confined by resolve; the window between listing a directory and opening it again is the filesystem's, and an os.Root has none.
