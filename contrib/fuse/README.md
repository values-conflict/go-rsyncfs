# rsyncfs FUSE

Mounts an rsync daemon as a read-only directory.  It is the [`Client`](../../api-design.md) of go-rsyncfs, given to the kernel through [go-fuse](https://github.com/hanwen/go-fuse), so anything which reads files can read an rsync module (or all of a daemon's modules, as top-level directories) without knowing rsync is involved.

This is a module of its own (`github.com/values-conflict/go-rsyncfs/contrib/fuse`), so that the FUSE dependency stays out of the library's `go.mod`.  `go test ./...` in the repository root does not build it; run the tests here.

## Use

```sh
# from a checkout (the module needs the library next to it, so it cannot be "go install"ed on its own yet)
cd contrib/fuse && go build -o rsyncfs ./cmd/rsyncfs

./rsyncfs rsync://example.org/stuff /mnt/stuff    # one module
./rsyncfs rsync://example.org /mnt/all            # every module, as directories
RSYNC_PASSWORD=hunter2 ./rsyncfs rsync://bob@example.org/private /mnt/private
```

A signal (or `fusermount -u`) unmounts it.  `rsyncfs -h` lists the flags: how long the kernel may trust a name or its attributes (`-timeout`, 10 seconds), how long a connection may sit idle (`-idle`), showing every file as yours (`-own`, since the daemon's ids mean something on its host and rarely here), and so on.

From Go, it is `rsyncfuse.Mount(mountpoint, fsys, opts)` with any `io/fs.FS`, a `*rsyncfs.Client` being the one it is made for.

## What each thing costs

Every question the kernel asks is a connection to the daemon (the protocol is one batch session per connection), so the shape of the adapter is the shape of what it avoids asking:

| the kernel does | the daemon is asked |
|-----------------|---------------------|
| `stat`, `lookup` | one entry, and then not again until the entry or attribute timeout is up |
| `opendir` | nothing |
| `readdir` (and `ls -l`, which is `READDIRPLUS`) | the directory, once, whatever the number of names in it |
| `open` of a file | the file, and its data starts to flow |
| `read`, in order or nearly | nothing: the stream the `open` started |
| `read` which goes back a long way | the file again, from the top |
| `readlink` | one entry |

The listing is held by the open directory, and the transfer by the open file: that state has an open and a release, which is the only reason it exists at all (the `Client` itself keeps none).

## Things to know

- the checksum which covers a file arrives after its last byte, so the read which reaches the end of the file is the one which fails, with `EIO`, if the data was damaged (what the kernel took from earlier reads is already cached, which a failure can only warn about)
- the kernel reads ahead with several requests at once and nothing orders their arrival, so the last megabyte read is kept to answer those which come a little late; a read which goes back further than that (a `seek` to the start of a big file, say) starts the transfer over
- the kernel is told that a file's data is good for as long as its size and modification time say so, which is the same bet rsync's own quick check makes
- a directory listing which the daemon reports as incomplete is delivered as far as it goes, and then it is `EIO`; a name which the daemon cannot find is "no such file" even when it also reported I/O errors, since a daemon of protocol 30 or older does for every name which is not there (what that gets wrong is a name inside a directory the daemon could not read, which is told as missing where a filesystem of its own would say it was not allowed)
- the protocol says nothing of how big a module is or what is free where it lives, so the counts which `df` shows are zero; the block size and the longest name are set, since programs divide and allocate by those
- a daemon which cannot be reached, or refuses the password, is an error from the command at once, with its own words, before anything is mounted
- an unexpected `EIO` is logged with its cause when `Options.Logger` is set (the `rsyncfs` command always sets it), since the application will only see "input/output error"
- the package starts no goroutines of its own, though go-fuse serves each request in one, so the `Client` is called concurrently, which it is built for

## Tests

```sh
go test ./...
```

Most of it needs no kernel: a real `Client` and a real `Server` are connected in memory and driven through go-fuse's own request handling, which is also where the costs in the table above are pinned (how many connections a listing, a lookup, or a whole file takes).

`TestMount` mounts for real, and reads through the kernel with ordinary system calls.  It skips where there is no `/dev/fuse` to use (or where mounting is not allowed), unless `RSYNCFUSE_REQUIRE_MOUNT` is set, which turns the skip into a failure for places which are meant to run it.  It tries `mount(2)` itself before `fusermount`, so it works as root in a container which has no `fusermount` at all.

The CI workflow (`.github/workflows/ci.yml`) installs `fuse3` and sets `RSYNCFUSE_REQUIRE_MOUNT`, so a runner which cannot mount fails the job instead of passing it by skipping.
