package rsyncfs

import (
	"io/fs"
	"path"
	"strings"
)

// sourceArg is one of a client's path arguments.
type sourceArg struct {
	pattern  string // module-relative, possibly with wildcards and backslash escapes
	contents bool   // a trailing "/" or ".": the directory's contents rather than the directory itself (upstream DOTDIR_NAME)
}

// sourceArgs turns a client's path arguments into places within the module named module (upstream glob_expand_module and sanitize_path).  Protected arguments arrive without backslash escapes.
func sourceArgs(args []string, module string, protected bool) []sourceArg {
	var sources []sourceArg
	for _, arg := range args {
		if arg == "" {
			continue
		}
		arg = strings.TrimPrefix(arg, module)
		pieces := []string{arg}
		if protected {
			pieces[0] = strings.ReplaceAll(arg, `\`, `\\`)
		} else {
			// older clients send several module paths as one space-separated argument
			pieces = strings.Split(arg, " "+module+"/")
		}
		for _, p := range pieces {
			if p == "" {
				continue
			}
			last := p[strings.LastIndex(p, "/")+1:]
			// cleaning against "/" keeps ".." from climbing out of the module
			clean := strings.TrimPrefix(path.Clean("/"+p), "/")
			s := sourceArg{pattern: clean, contents: last == "" || last == "." || last == ".."}
			if clean == "" {
				s = sourceArg{pattern: ".", contents: true}
			}
			sources = append(sources, s)
		}
	}
	return sources
}

// unescape removes the backslash escapes from a path.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// hasWildcard reports whether s has an unescaped wildcard.
func hasWildcard(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '*', '?', '[':
			return true
		}
	}
	return false
}

// expandWildcards returns the paths in fsys which pattern matches.  A pattern which matches nothing stands for itself, so that it is then reported as missing.
func expandWildcards(fsys fs.FS, pattern string) []string {
	if !hasWildcard(pattern) {
		return []string{unescape(pattern)}
	}
	matches := []string{"."}
	for _, component := range strings.Split(pattern, "/") {
		var next []string
		for _, dir := range matches {
			if !hasWildcard(component) {
				next = append(next, path.Join(dir, unescape(component)))
				continue
			}
			resolved, _, err := resolve(fsys, dir, true)
			if err != nil {
				continue
			}
			entries, err := fs.ReadDir(fsys, resolved)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if ok, err := path.Match(component, e.Name()); err == nil && ok {
					next = append(next, path.Join(dir, e.Name()))
				}
			}
		}
		matches = next
	}
	if len(matches) == 0 {
		return []string{unescape(pattern)}
	}
	return matches
}
