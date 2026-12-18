package rsyncfs

// Skipped port: upstream testsuite test sender-readlink-atfd_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: the sender reads the target of a symbolic link by its path, so a parent component of it which a hostile user flips between a directory and a link out of the module, in the moments between the scan and the read, makes it name a link which is not the module's.  The fix reads it through the directory it holds open.  The test races a flipper process against the sender until it either leaks the outside link or runs out of time.
//
// Why it does not port: the race is the filesystem's to defend, and the Server cannot see it.  resolve (paths.go) replaces every link on the way to a path with its target, refusing any which leads out, before the filesystem is asked for anything, which a test of static links pins (TestResolveStaysInside); what is left is the window between that and the filesystem's own use of the name, which os.DirFS leaves open and the filesystem of an os.Root closes, as ServerModule.FS says.  A port would be a flipper racing one of them, which tests that filesystem.
