// Command rsyncfs mounts an rsync daemon's module (or all of its modules) as a read-only filesystem.
//
//	rsyncfs [flags] rsync://[user@]host[:port][/module] mountpoint
//
// With no module, the daemon's modules are the top-level directories.  A password for user comes from the RSYNC_PASSWORD environment variable, as it does for rsync itself.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/values-conflict/go-rsyncfs"
	rsyncfuse "github.com/values-conflict/go-rsyncfs/contrib/fuse"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("rsyncfs: ")
	if err := run(os.Args[1:], os.Getenv("RSYNC_PASSWORD")); err != nil {
		log.Fatal(err)
	}
}

func run(args []string, password string) error {
	flags := flag.NewFlagSet("rsyncfs", flag.ContinueOnError)
	var (
		debug       = flags.Bool("debug", false, "log every request the kernel makes")
		allowOther  = flags.Bool("allow-other", false, "let other users see the mount (fusermount wants user_allow_other in /etc/fuse.conf)")
		directMount = flags.Bool("direct-mount", false, "call mount(2) itself before trying fusermount (needs CAP_SYS_ADMIN)")
		own         = flags.Bool("own", false, "show every file as owned by the user who mounts it, in place of the ids the daemon reports")
		timeout     = flags.Duration("timeout", rsyncfuse.DefaultTimeout, "how long the kernel may remember names and attributes before asking the daemon again")
		idle        = flags.Duration("idle", time.Minute, "how long a connection to the daemon may go without a byte moving before it is given up on")
	)
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "usage: rsyncfs [flags] rsync://[user@]host[:port][/module] mountpoint\n\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		flags.Usage()
		return errors.New("want an rsync:// URL and a mountpoint")
	}
	target, err := parseTarget(flags.Arg(0))
	if err != nil {
		return err
	}

	client := &rsyncfs.Client{
		Module: target.module,
		Dial: func(string) (io.ReadWriteCloser, error) {
			conn, err := net.DialTimeout("tcp", target.addr, *idle)
			if err != nil {
				return nil, err
			}
			return idleConn{conn, *idle}, nil
		},
	}
	if target.user != "" {
		if password == "" {
			return fmt.Errorf("%s needs a password: set RSYNC_PASSWORD", target.user)
		}
		client.AuthUser = target.user
		client.AuthResponse = rsyncfs.PasswordAuth(password)
	}

	// a module is looked at by Mount, but all of a daemon's modules have no root of their own to look at, so they are listed: an unreachable daemon is told here, plainly, and not found out inside mount(2)
	if target.module == "" {
		if _, err := fs.ReadDir(client, "."); err != nil {
			return fmt.Errorf("list the modules of %s: %w", target.addr, err)
		}
	}

	opts := &rsyncfuse.Options{
		Name:         "rsyncfs#" + flags.Arg(0),
		EntryTimeout: *timeout,
		AttrTimeout:  *timeout,
		AllowOther:   *allowOther,
		DirectMount:  *directMount,
		Debug:        *debug,
		Logger:       log.Default(),
	}
	if *own {
		uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
		opts.UID, opts.GID = &uid, &gid
	}
	server, err := rsyncfuse.Mount(flags.Arg(1), client, opts)
	if err != nil {
		return fmt.Errorf("mount: %w", err)
	}

	// a signal unmounts, which is also what ends Wait
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		if err := server.Unmount(); err != nil {
			log.Printf("unmount: %v", err)
		}
	}()
	server.Wait()
	return nil
}

// target is where an rsync:// URL points.
type target struct {
	addr   string // host:port
	user   string
	module string // empty for all of the daemon's modules
}

// parseTarget reads an rsync://[user@]host[:port][/module] URL.
func parseTarget(raw string) (target, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return target{}, fmt.Errorf("parse %q: %w", raw, err)
	}
	switch {
	case u.Scheme != "rsync":
		return target{}, fmt.Errorf("%q is not an rsync:// URL", raw)
	case u.Hostname() == "":
		return target{}, fmt.Errorf("%q names no host", raw)
	}
	if _, has := u.User.Password(); has {
		return target{}, errors.New("a password does not go in the URL (anyone can read a command line): set RSYNC_PASSWORD")
	}
	module := strings.Trim(u.Path, "/")
	if strings.Contains(module, "/") {
		return target{}, fmt.Errorf("%q names a path in a module, and only the module itself can be mounted", raw)
	}
	return target{
		addr:   net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "873")),
		user:   u.User.Username(),
		module: module,
	}, nil
}

// idleConn gives up on a connection which has gone quiet, rather than on one which is merely long: each read and write extends the deadline, so a big transfer is fine and a hung daemon is not.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c idleConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c idleConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
