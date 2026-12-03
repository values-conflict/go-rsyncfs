package rsyncfs

// Runnable examples of the main Server and Client entry points.  The data comes from in-memory [fstest.MapFS] values and the transport is loopback TCP: one listener standing in for the daemon's accept loop, one [Server.HandleConnection] goroutine per accepted connection -- the library itself owns neither sockets nor goroutines.

import (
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
