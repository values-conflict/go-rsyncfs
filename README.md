# go-rsyncfs

The rsync daemon protocol, as a Go library.  `Client` presents a remote rsync module as an `io/fs.FS`; `Server` serves local `io/fs.FS` modules over the protocol.  Library-first: no CLI, no sockets, no encryption -- callers wire up transport (TCP, SSH, pipes, etc) themselves.

Protocol versions 20 through 33 (headroom to 40), with optional pinning to a specific version.  Instances are constructed once and reused across operations; the library never spawns goroutines.

```go
// Serve a local directory as rsync module "stuff"
root, _ := os.OpenRoot("/path/to/stuff") // confines the server to the directory
srv, _ := rsyncfs.NewServer(&rsyncfs.ServerModule{
    Name: "stuff",
    FS:   root.FS(),
})
srv.HandleConnection(conn) // one call per caller-accepted connection

// Browse a remote module as a filesystem
client := &rsyncfs.Client{
    Module: "stuff",
    Dial: func(string) (io.ReadWriteCloser, error) {
        return net.Dial("tcp", "rsync.example.org:873")
    },
}
fs.WalkDir(client, ".", walk)
f, _ := client.Open("subdir/file.txt")
```

A `Client` is configuration only, so it is safe for concurrent use: every operation dials its own connection and asks the daemon for just what it needs.  File data streams from the connection as it is read, and the protocol's whole-file checksum is checked at the end, so a bad transfer fails in place of `io.EOF`.  With no `Module`, the daemon's modules are the top-level directories.

Testing is trivial: `rsyncfs.BufPipe()` connects a `Client` directly to a `Server` in memory (plain `net.Pipe`/`io.Pipe` deadlock on the handshake, hence the bounded variant).

## Layout

- root package `rsyncfs` -- `Client` and `Server`, the transport-agnostic API
- `protocol` -- wire protocol: greeting exchange, authentication, file list encoding, delta stream
- `protocol/mux` -- rsync's multiplexed I/O framing
- `contrib/fuse` -- a module of its own (so the library gains no dependency) which mounts a `Client` through FUSE, with an `rsyncfs` command to go with it

## Status

v1: read-only transfers, metadata within what `io/fs.FS` covers (sizes, mtimes, permissions, symlinks, plus ownership where known), optional authentication via callbacks.  Writability (push), matching up hard links across directories in the `Client`, xattrs and device files, partial-transfer caching, and on-the-wire compression are planned future work -- see `goals.md`.

The server honors what a client asks for (paths, wildcards, recursion, listings, dry runs, etc) and refuses by name what it cannot do, including compression (`-z`), checksum mode (`-c`), filter rules (`--exclude`), relative paths (`-R`), and pushes.  Non-regular files other than directories and symlinks are skipped.

Integration tests run against the real upstream `rsync` binaries (including old versions covering protocols 27-33 from `.upstream/old_versions/`, and the current build pinned to each protocol from 20 up), both as clients of our `Server` and as daemons for our `Client`, without any network ports (the one exception is rsync 3.5.1, which takes only an IP socket as its inetd one, and so gets a loopback socket which lives just long enough to accept the connection).  They skip under `go test -short`.
