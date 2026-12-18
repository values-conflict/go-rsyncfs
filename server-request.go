package rsyncfs

import (
	"strconv"
	"strings"
)

// request is what a client's command line asks of the daemon.  The arguments decide which fields and phases exist on the wire, so one which is not understood cannot safely be ignored: it lands in unsupported, and the request is refused.
type request struct {
	sender     bool // the client wants to pull
	clientInfo string

	// what to list
	recurse bool // -r
	dirs    bool // -d
	paths   []string

	// which file list fields the client expects
	links      bool // -l
	devices    bool // -D
	specials   bool // -D, or --specials
	uid        bool // -o
	gid        bool // -g
	hardLinks  bool // -H
	numericIDs bool // --numeric-ids: no id lists

	// how to transfer
	dryRun        bool // -n: acknowledge requests without sending data
	inplace       bool // --inplace: the client reconstructs over its basis file
	ignoreMissing bool // --ignore-missing-args
	ignoreErrors  bool // --ignore-errors
	checksumSeed  int32

	protectArgs bool // -s: the rest of the arguments follow separately
	pathsSeen   bool // the "." which ends the options has gone by

	// these change what is exchanged during algorithm negotiation, which has to be honored even for a request about to be refused
	compress       bool // -z
	compressChoice bool // the client named a compressor, so sends no list of them
	checksumChoice bool // the client named a checksum, so sends no list of them

	unsupported []string
}

// parse reads one set of client arguments (upstream parse_arguments, limited to what a client sends a daemon; see upstream server_options).  A request using protected arguments parses two sets.
func (r *request) parse(args []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case r.pathsSeen:
			r.paths = append(r.paths, arg)
		case arg == ".":
			r.pathsSeen = true
		case strings.HasPrefix(arg, "--"):
			name, value, _ := strings.Cut(arg, "=")
			if name == "--backup-dir" && value == "" {
				i++ // its value is a separate argument
			}
			r.parseLong(arg, name, value)
		case strings.HasPrefix(arg, "-B"):
			// the block size is the generator's business
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
			r.parseShort(arg[1:])
		default:
			r.unsupported = append(r.unsupported, arg)
		}
	}
}

func (r *request) parseLong(arg, name, value string) {
	switch name {
	case "--server":
	case "--sender":
		r.sender = true
	case "--specials":
		r.specials = true
	case "--no-specials":
		r.specials = false
	case "--numeric-ids":
		r.numericIDs = true
	case "--inplace":
		r.inplace = true
	case "--ignore-missing-args":
		r.ignoreMissing = true
	case "--ignore-errors":
		r.ignoreErrors = true
	case "--checksum-seed":
		seed, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			r.unsupported = append(r.unsupported, arg)
		}
		r.checksumSeed = int32(seed)
	case "--delete", "--delete-before", "--delete-during", "--delete-delay", "--delete-after", "--delete-excluded", "--force", "--max-delete":
		// deletion happens at the receiver; old clients mention it anyway
	case "--list-only", "--partial", "--timeout", "--bwlimit", "--backup-dir", "--suffix", "--max-alloc", "--safe-links", "--use-qsort", "--info", "--debug", "--msgs2stderr", "--no-msgs2stderr", "--log-format", "--stats", "--no-W":
		// these concern the client's own side, output, or pacing, and change nothing on the wire
	case "--checksum-choice":
		r.checksumChoice = true
		r.unsupported = append(r.unsupported, arg)
	case "--compress-choice", "--new-compress", "--old-compress":
		r.compress, r.compressChoice = true, true
		r.unsupported = append(r.unsupported, arg+" (compression)")
	default:
		r.unsupported = append(r.unsupported, arg)
	}
}

func (r *request) parseShort(flags string) {
	for i, c := range flags {
		switch c {
		case 'e':
			// the rest of the argument is the client's capability string
			r.clientInfo = flags[i+1:]
			return
		case 'r':
			r.recurse = true
		case 'd':
			r.dirs = true
		case 'l':
			r.links = true
		case 'D':
			r.devices, r.specials = true, true
		case 'o':
			r.uid = true
		case 'g':
			r.gid = true
		case 'H':
			r.hardLinks = true
		case 'n':
			r.dryRun = true
		case 's':
			r.protectArgs = true
		case 'v', 'q', 'b', 'u', 'W', 't', 'p', 'E', 'I', 'S':
			// verbosity, and choices made entirely by the client
		case 'z':
			r.compress = true
			r.unsupported = append(r.unsupported, "-z (compression)")
		default:
			r.unsupported = append(r.unsupported, "-"+string(c))
		}
	}
}
