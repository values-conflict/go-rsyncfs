module github.com/values-conflict/go-rsyncfs/contrib/fuse

go 1.26

require (
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/values-conflict/go-rsyncfs v0.0.0
)

require (
	golang.org/x/crypto v0.54.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
)

replace github.com/values-conflict/go-rsyncfs => ../..
