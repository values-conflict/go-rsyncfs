<!-- remove from file when complete; keep a double space between TODO entries so they're more readable / digestible -->
<!-- sub-bullets (2-space indent, `-`, cuddled -- no blank line between parent and sub-bullets, nor between sibling sub-bullets) are for related side notes subordinate to the main item but distinct enough to stand alone -- use a semicolon continuation for the same thought, a sub-bullet for a related angle, and a new top-level entry for a separate concern; sub-sub-bullets are fine too -->

- should we summarize the relevant tianonfmt rules here somewhere so they're easier/quicker to reference?  maybe make the upstream tianonfmt docs themselves tighter somehow?

- let a `Client` ask for a whole tree in one request, instead of one connection per directory
  - it is also the only way to match up hard links across directories: from protocol 30 a daemon only groups hard links within one request, and `Client` lists a single entry or directory at a time
  - it is in tension with `goals.md` asking each operation for only what it needs

- `os.Root` cannot serve names below a directory which can be searched but not read, since Go opens each parent for reading rather than with `O_PATH` (https://go.dev/issue/81605, with a change open to fix it in https://go.dev/cl/838745)
  - once a Go release fixes it, drop the notes about it from `api-design.md` and `ServerModule.FS`, and raise the Go version in `go.mod`
