package rsyncfs

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// Releases of rsync before 3.0 can strip the "./" which protects a requested name beginning with "-", and then take the name for options (releases through 2.6.6 do, at least with "use chroot = no").  Such a name is instead asked for as the whole module, recursively, behind filter rules which keep only it and the directories on the way to it: filter rules are never read as options, and a daemon only descends into the directories they keep.

// needsRules reports whether q has to be asked for through filter rules.
func (q query) needsRules(oldRelease bool) bool { return oldRelease && strings.HasPrefix(q.path, "-") }

// rules are the filter rules which keep what q asks for and the directories on the way to it.
func (q query) rules() []string {
	var rules []string
	parts := strings.Split(q.path, "/")
	for i := range parts {
		// without a trailing slash, so that a symbolic link on the way is seen too
		rules = append(rules, "+ "+rulePattern(strings.Join(parts[:i+1], "/"), ""))
	}
	if q.contents {
		rules = append(rules, "+ "+rulePattern(q.path, "/*"))
	}
	return append(rules, "- *")
}

var wildcardEscaper = strings.NewReplacer("*", "[*]", "?", "[?]", "[", "[[]", `\`, `[\\]`)

// rulePattern is the filter pattern, anchored at the module root, which matches the path name followed by suffix, where only the suffix may hold wildcards.
func rulePattern(name, suffix string) string {
	// upstream compares a pattern literally unless it holds a wildcard, and only then does a backslash escape anything
	if strings.ContainsAny(name+suffix, "*?[") {
		name = wildcardEscaper.Replace(name)
	}
	return "/" + name + suffix
}

// rulesAllow reports whether name may appear in the answer to q's rules.
func (q query) rulesAllow(name string) bool {
	if name == "." || name == q.path || strings.HasPrefix(q.path, name+"/") {
		return true
	}
	base, below := strings.CutPrefix(name, q.path+"/")
	return q.contents && below && base != "" && base != "." && base != ".." && !strings.Contains(base, "/")
}

// redirect reports a symbolic link which the daemon did not follow because of the way it had to be asked.
type redirect struct {
	at   string // the path of the link
	link *protocol.FlistEntry
	rest string // what was wanted beneath it
}

func (r *redirect) Error() string { return "unfollowed symbolic link " + r.at }

// ruledAnswer turns the answer to q's rules into the one which asking for q by name would have brought, noting the file list index of a wanted entry.
func (s *session) ruledAnswer(q query, entries []*protocol.FlistEntry) ([]*protocol.FlistEntry, error) {
	byName := make(map[string]*protocol.FlistEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	parts := strings.Split(q.path, "/")
	for i := 1; i < len(parts); i++ {
		at := strings.Join(parts[:i], "/")
		switch e := byName[at]; {
		case e == nil:
			return nil, nil
		case wireModeIsSymlink(e.Mode):
			return nil, &redirect{at: at, link: e, rest: strings.Join(parts[i:], "/")}
		case !wireModeIsDir(e.Mode):
			return nil, nil
		}
	}
	wanted := byName[q.path]
	if wanted == nil {
		return nil, nil
	}
	// renamed returns a copy of e as it would have been listed
	renamed := func(e *protocol.FlistEntry, name string) *protocol.FlistEntry {
		c := *e
		c.Name = name
		return &c
	}
	if !q.contents {
		// a file is asked for by its place in the list, which both ends sort the same way
		sorted := slices.Clone(entries)
		slices.SortStableFunc(sorted, func(a, b *protocol.FlistEntry) int {
			return flistNameCmp(a.Name, wireModeIsDir(a.Mode), b.Name, wireModeIsDir(b.Mode), s.version)
		})
		s.fileNdx = int32(slices.Index(sorted, wanted))
		return []*protocol.FlistEntry{renamed(wanted, path.Base(q.path))}, nil
	}
	switch {
	case wireModeIsSymlink(wanted.Mode):
		return nil, &redirect{at: q.path, link: wanted}
	case !wireModeIsDir(wanted.Mode):
		return nil, nil
	}
	answer := []*protocol.FlistEntry{renamed(wanted, ".")}
	for _, e := range entries {
		if path.Dir(e.Name) == q.path {
			answer = append(answer, renamed(e, path.Base(e.Name)))
		}
	}
	return answer, nil
}

// ask asks the daemon for q in a connection of its own, returning the session with the answer read.  Symbolic links which the daemon left unfollowed, because of the way it had to be asked, are followed here.
func (c *Client) ask(q query) (s *session, entries []*protocol.FlistEntry, incomplete, err error) {
	for links := 0; ; links++ {
		if s, err = c.connect(q); err != nil {
			return nil, nil, nil, err
		}
		entries, incomplete, err = s.readList(q)
		var link *redirect
		if !errors.As(err, &link) {
			if err != nil {
				s.close()
				return nil, nil, nil, err
			}
			return s, entries, incomplete, nil
		}
		s.end()
		if links >= maxLinks {
			return nil, nil, nil, errTooManyLinks
		}
		target, err := c.linkTarget(link.at, link.link)
		if err != nil {
			return nil, nil, nil, err
		}
		if q.path = path.Join(target, link.rest); !fs.ValidPath(q.path) {
			return nil, nil, nil, errOutsideModule
		}
	}
}
