<!-- remove from file when complete; keep a double space between TODO entries so they're more readable / digestible -->
<!-- sub-bullets (2-space indent, `-`, cuddled -- no blank line between parent and sub-bullets, nor between sibling sub-bullets) are for related side notes subordinate to the main item but distinct enough to stand alone -- use a semicolon continuation for the same thought, a sub-bullet for a related angle, and a new top-level entry for a separate concern -->

- should we summarize the relevant tianonfmt rules here somewhere so they're easier/quicker to reference?  maybe make the upstream tianonfmt docs themselves tighter somehow?

- upstream prefers the xxHash transfer checksums; are those worth a third-party dependency?

- add the access control callback (a `hosts allow/deny` equivalent) which `goals.md` calls for, or change the goal
  - a caller can already filter by address before `HandleConnection`, but not per module; the library never sees the address, so how should it reach the callback?

- report hard links through `Client`, and write hard link groups from `FlistWriter` and `Server` at protocol 30 and later
  - from protocol 30 the wire only groups entries within one file list, and `Client` lists a single entry or directory at a time, so links in different directories cannot be matched up
  - `Server` can only know of links where a module's `fs.FS` exposes device and inode numbers

- can a module backed by `os.Root` work below search-only directories?  Go's `rootOpenDir` opens each parent for reading rather than with `O_PATH`, so it needs a change in Go or an `fs.FS` of our own
