package rsyncfs

// Skipped port: upstream testsuite test symlink-race-source_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: the source of a copy is a tree which an unprivileged user can change, and who flips a parent component of a file between a directory and a link out of the tree can have the sender read a file it was not meant to, in the moments between listing it and opening it.  A link which is static is noticed when the tree is walked and copied as a link.  The fix opens each file by way of the directories which are held open from the root of the transfer.
//
// Why it does not port: as for sender-readlink-atfd, the race is the filesystem's.  openRegular (server-send.go) opens a file by the name resolve confined, and checks what it found is still a regular file; whether that name can be made to lead somewhere else by the time the filesystem acts on it is for the filesystem to say, and os.DirFS can be raced where an os.Root cannot, so ServerModule.FS says to prefer the latter.  A test would race one of them.
