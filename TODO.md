<!-- remove from file when complete; keep a double space between TODO entries so they're more readable / digestible -->
<!-- sub-bullets (2-space indent, `-`, cuddled -- no blank line between parent and sub-bullets, nor between sibling sub-bullets) are for related side notes subordinate to the main item but distinct enough to stand alone -- use a semicolon continuation for the same thought, a sub-bullet for a related angle, and a new top-level entry for a separate concern; sub-sub-bullets are fine too -->

- let a `Client` ask for a whole tree in one request, instead of one connection per directory, as a method of its own (`goals.md` keeps anything with a lifecycle out of the plain `fs.FS` behaviour)
  - it is the only way to match up hard links across directories: from protocol 30 a daemon only groups hard links within one request, and `Client` lists a single entry or directory at a time
  - the daemon sends one flat list for it, since the `Client` does not offer incremental recursion (`clientInfo`), and a `Server` already serves `-r`
  - it holds the whole list in memory and gives nothing before all of it has arrived, so it is for a caller which walks a tree or needs to know which names are one file, and `contrib/fuse` (which lists one directory when it is asked to) is not one; it waits for such a caller

- `os.Root` cannot serve names below a directory which can be searched but not read, since Go opens each parent for reading rather than with `O_PATH` (https://go.dev/issue/81605, with a change open to fix it in https://go.dev/cl/838745)
  - once a Go release fixes it, drop the notes about it from `api-design.md`, `ServerModule.FS`, `upstream-search-only-held-dirfd_test.go`, and the entry for that test in `upstream-ports.md`
  - the Go version in `go.mod` stays where it is, since the library only takes an `fs.FS` and never calls `os.Root` itself
