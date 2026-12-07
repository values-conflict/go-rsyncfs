package rsyncfs

// Runnable examples of the main Server and Client entry points.  The data comes from in-memory [fstest.MapFS] values and the transport is loopback TCP: one listener standing in for the daemon's accept loop, one [Server.HandleConnection] goroutine per accepted connection -- the library itself owns neither sockets nor goroutines.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"testing/fstest"
)

// startExampleServer serves s on a loopback TCP listener, returning a [Client.Dial] for it; the returned stop function closes the listener.
func startExampleServer(s *Server) (func(string) (io.ReadWriteCloser, error), func()) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = s.HandleConnection(conn) // a real daemon would log this
			}()
		}
	}()
	dial := func(string) (io.ReadWriteCloser, error) {
		return net.Dial("tcp", ln.Addr().String())
	}
	return dial, func() { _ = ln.Close() }
}

// exampleServer is a server with a "data" module holding a greeting.
func exampleServer(auth func(username, digest, challenge string) ([]byte, error)) *Server {
	server, err := NewServer(&ServerModule{
		Name:    "data",
		Comment: "the example data",
		FS: fstest.MapFS{
			"hello.txt": &fstest.MapFile{Data: []byte("hello, rsync!")},
		},
		AuthCallback: auth,
	})
	if err != nil {
		panic(err)
	}
	return server
}

// ExampleServer serves a module backed by [fstest.MapFS] over loopback TCP, then reads a file from it with a [Client].
func ExampleServer() {
	server := exampleServer(nil)
	// the server's LogSink receives the log-level control frames its peer emits
	server.LogSink = func(code uint8, text string) {
		fmt.Fprint(os.Stderr, text)
	}

	// the library has no listener of its own: the caller owns the accept loop and calls HandleConnection for each connection (see startExampleServer)
	dial, stop := startExampleServer(server)
	defer stop()

	data, err := fs.ReadFile(&Client{Module: "data", Dial: dial}, "hello.txt")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(data))

	// Output:
	// hello, rsync!
}

// ExampleClient uses a [Client] as an ordinary [fs.FS].
func ExampleClient() {
	dial, stop := startExampleServer(exampleServer(nil))
	defer stop()

	// the Client is plain configuration: the module, and a Dial which produces a connection to the daemon (here plain TCP, but an SSH session or any io.ReadWriteCloser works as well)
	client := &Client{Module: "data", Dial: dial}

	err := fs.WalkDir(client, ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			fmt.Println(path)
		}
		return err
	})
	if err != nil {
		panic(err)
	}

	// a file's data streams from the connection as it is read, and is verified when the end is reached
	f, err := client.Open("hello.txt")
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if _, err := io.Copy(os.Stdout, f); err != nil {
		panic(err)
	}

	// Output:
	// .
	// hello.txt
	// hello, rsync!
}

// ExampleServer_auth serves a module which requires the "zerocool" username -- the rsync secrets-file flow, where the server generates a random challenge and the client proves it knows the password.
func ExampleServer_auth() {
	// the callback gets the username the client sent, the negotiated digest, and the challenge the server generated, and returns the response it expects (which PasswordAuth computes from the password)
	dial, stop := startExampleServer(exampleServer(func(username, digest, challenge string) ([]byte, error) {
		if username != "zerocool" {
			return nil, fmt.Errorf("unknown user %q", username)
		}
		return PasswordAuth("hack the planet")(digest, challenge)
	}))
	defer stop()

	client := &Client{
		Module:       "data",
		AuthUser:     "zerocool",
		AuthResponse: PasswordAuth("hack the planet"),
		Dial:         dial,
	}
	data, err := fs.ReadFile(client, "hello.txt")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(data))

	// the wrong credentials are refused
	client.AuthUser, client.AuthResponse = "werner", PasswordAuth("my voice is my passport")
	_, err = fs.ReadFile(client, "hello.txt")
	fmt.Println(err)

	// Output:
	// hello, rsync!
	// open hello.txt: read server response: auth failed on module data
}

// ExampleServer_access limits modules by the address of the peer -- the "hosts allow" and "hosts deny" of rsyncd.conf.  The library never sees an address, but the caller's accept loop does, so it gives each connection a [Server] holding just the modules that peer may use.  A [Server] is only a list of modules, so making one for each connection costs nothing, and a module a peer may not use is unknown to it, as with upstream's "list = no".
func ExampleServer_access() {
	public := &ServerModule{Name: "public", FS: fstest.MapFS{"readme": &fstest.MapFile{Data: []byte("for everyone")}}}
	private := &ServerModule{Name: "private", FS: fstest.MapFS{"readme": &fstest.MapFile{Data: []byte("for the office")}}}

	// the caller's own rules, here by prefix (a real one would parse the address and match networks)
	allowed := func(addr string) []*ServerModule {
		if strings.HasPrefix(addr, "10.") {
			return []*ServerModule{public, private}
		}
		return []*ServerModule{public}
	}
	// connect stands for accepting a connection from addr
	connect := func(addr string) func(string) (io.ReadWriteCloser, error) {
		return func(string) (io.ReadWriteCloser, error) {
			server, err := NewServer(allowed(addr)...)
			if err != nil {
				return nil, err
			}
			serverConn, clientConn := BufPipe()
			go func() {
				defer serverConn.Close()
				_ = server.HandleConnection(serverConn) // a real daemon would log this
			}()
			return clientConn, nil
		}
	}

	for _, addr := range []string{"10.0.0.7", "192.0.2.1"} {
		modules, err := fs.ReadDir(&Client{Dial: connect(addr)}, ".")
		if err != nil {
			panic(err)
		}
		for _, m := range modules {
			// the entries beginning with "." carry the modules' comments
			if strings.HasPrefix(m.Name(), ".") {
				continue
			}
			data, err := fs.ReadFile(&Client{Module: m.Name(), Dial: connect(addr)}, "readme")
			fmt.Printf("%s sees %s: %s %v\n", addr, m.Name(), data, err)
		}
		// asking for a module by name does not find a hidden one either
		_, err = fs.ReadFile(&Client{Module: "private", Dial: connect(addr)}, "readme")
		fmt.Printf("%s asks for private: found = %t\n", addr, !errors.Is(err, fs.ErrNotExist))
	}

	// Output:
	// 10.0.0.7 sees private: for the office <nil>
	// 10.0.0.7 sees public: for everyone <nil>
	// 10.0.0.7 asks for private: found = true
	// 192.0.2.1 sees public: for everyone <nil>
	// 192.0.2.1 asks for private: found = false
}

// ExampleClient_rootMode creates a [Client] with no Module, where the modules are top-level directories.
func ExampleClient_rootMode() {
	server, err := NewServer(
		&ServerModule{Name: "public", Comment: "public data", FS: fstest.MapFS{
			"welcome.txt": &fstest.MapFile{Data: []byte("welcome!")},
		}},
		&ServerModule{Name: "data", Comment: "the example data", FS: fstest.MapFS{}},
	)
	if err != nil {
		panic(err)
	}
	dial, stop := startExampleServer(server)
	defer stop()
	root := &Client{Dial: dial}

	// each module appears once as a directory and, for its comment, once as a hidden ".<module>\t<comment>" symbolic link to it
	entries, err := root.ReadDir(".")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		if comment, ok := strings.CutPrefix(e.Name(), "."); ok {
			module, comment, _ := strings.Cut(comment, "\t")
			fmt.Printf("%s: %s\n", module, comment)
		}
	}

	data, err := fs.ReadFile(root, "public/welcome.txt")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(data))

	// Output:
	// data: the example data
	// public: public data
	// welcome!
}
