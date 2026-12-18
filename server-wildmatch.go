package rsyncfs

import "strings"

const (
	wildFalse = 0
	wildTrue  = 1

	// a mismatch which no amount of backtracking in the callers can mend (upstream ABORT_ALL)
	wildAbortAll = -1
	// a mismatch at a "/", which only a "**" further up can get past (upstream ABORT_TO_STARSTAR)
	wildAbortToStarStar = -2
)

// wildmatch reports whether pattern matches the whole of text, the way a daemon matches the wildcards in a client's path arguments (upstream wildmatch in lib/wildmatch.c).  It differs from [path.Match] in the places a client can see: "[!x]" negates a class as well as "[^x]", classes may hold POSIX names such as "[[:alpha:]]", "*" and "?" never match a "/", and "**" matches anything at all.  A malformed pattern matches nothing.  Classes are those of the C locale, which is ASCII only.
func wildmatch(pattern, text string) bool {
	return dowild(pattern, 0, text, 0) == wildTrue
}

// at is the byte of s at index i, or NUL past its end: the patterns and texts upstream compares are NUL-terminated, and the port keeps that shape so that it can be read against the original.
func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

// dowild matches the pattern from index p against the text from index t (upstream dowild).
func dowild(pattern string, p int, text string, t int) int {
	for ; at(pattern, p) != 0; t, p = t+1, p+1 {
		pc, tc := at(pattern, p), at(text, t)
		if tc == 0 && pc != '*' {
			return wildAbortAll
		}
		switch pc {
		case '?':
			// anything but "/"
			if tc == '/' {
				return wildFalse
			}
		case '*':
			return wildStar(pattern, p, text, t)
		case '[':
			matched, wellFormed := wildClass(pattern, &p, tc)
			if !wellFormed {
				return wildAbortAll
			}
			if !matched || tc == '/' {
				return wildFalse
			}
		default:
			// a backslash makes the next character literal, and a pattern which ends there cannot match
			if pc == '\\' {
				p++
				pc = at(pattern, p)
			}
			if tc != pc {
				return wildFalse
			}
		}
	}
	if at(text, t) != 0 {
		return wildFalse
	}
	return wildTrue
}

// wildStar matches the run of "*" at index p of pattern, and what follows it, against the text from index t.
func wildStar(pattern string, p int, text string, t int) int {
	special := false // "**", which may match a "/"
	if p++; at(pattern, p) == '*' {
		for p++; at(pattern, p) == '*'; p++ {
		}
		special = true
	}
	if at(pattern, p) == 0 {
		// a trailing "**" matches everything, and a trailing "*" what has no more slashes
		if !special && strings.IndexByte(text[min(t, len(text)):], '/') >= 0 {
			return wildFalse
		}
		return wildTrue
	}
	for tc := at(text, t); tc != 0; tc = at(text, t) {
		if matched := dowild(pattern, p, text, t); matched != wildFalse {
			if !special || matched != wildAbortToStarStar {
				return matched
			}
		} else if !special && tc == '/' {
			return wildAbortToStarStar
		}
		t++
	}
	return wildAbortAll
}

// wildClass matches the byte tc against the bracket expression which starts at *p, and leaves *p on its closing "]".  wellFormed is false for an expression which does not end or names a class which does not exist.
func wildClass(pattern string, p *int, tc byte) (matched, wellFormed bool) {
	*p++
	pc := at(pattern, *p)
	negated := pc == '!' || pc == '^'
	if negated {
		*p++
		pc = at(pattern, *p)
	}
	var prev byte
	// a "]" which comes first is a member like any other, so the check for the end only follows the first one (upstream's do-while)
	for first := true; ; first = false {
		if !first {
			prev = pc
			*p++
			if pc = at(pattern, *p); pc == ']' {
				break
			}
		}
		switch {
		case pc == 0:
			return false, false
		case pc == '\\':
			*p++
			if pc = at(pattern, *p); pc == 0 {
				return false, false
			}
			if tc == pc {
				matched = true
			}
		case pc == '-' && prev != 0 && at(pattern, *p+1) != 0 && at(pattern, *p+1) != ']':
			// a range, whose end may be escaped
			*p++
			if at(pattern, *p) == '\\' {
				*p++
			}
			if pc = at(pattern, *p); pc == 0 {
				return false, false
			}
			if tc <= pc && tc >= prev {
				matched = true
			}
			pc = 0 // so that the end of the range does not start another
		case pc == '[' && at(pattern, *p+1) == ':':
			class, end, found := wildNamedClass(pattern, *p+2)
			if end < 0 || found && class == nil {
				return false, false
			}
			if !found {
				// no ":]", so this "[" is a member like any other, and the ":" after it is read next
				if tc == '[' {
					matched = true
				}
				continue
			}
			*p = end
			if class(tc) {
				matched = true
			}
			pc = 0
		default:
			if tc == pc {
				matched = true
			}
		}
	}
	return matched != negated, true
}

// wildNamedClass reads what follows a "[:" at index start of pattern.  end is the index of the next "]", or -1 if there is none.  found is false when what precedes that "]" does not end in ":", so it is no named class at all, and class is nil when it is one with a name which does not exist.
func wildNamedClass(pattern string, start int) (class func(byte) bool, end int, found bool) {
	end = strings.IndexByte(pattern[min(start, len(pattern)):], ']')
	if end < 0 {
		return nil, -1, false
	}
	end += start
	if end == start || pattern[end-1] != ':' {
		return nil, end, false
	}
	switch pattern[start : end-1] {
	case "alnum":
		class = func(c byte) bool { return isAlpha(c) || isDigit(c) }
	case "alpha":
		class = isAlpha
	case "blank":
		class = func(c byte) bool { return c == ' ' || c == '\t' }
	case "cntrl":
		class = func(c byte) bool { return c < ' ' || c == 0x7f }
	case "digit":
		class = isDigit
	case "graph":
		class = func(c byte) bool { return c > ' ' && c < 0x7f }
	case "lower":
		class = func(c byte) bool { return c >= 'a' && c <= 'z' }
	case "print":
		class = func(c byte) bool { return c >= ' ' && c < 0x7f }
	case "punct":
		class = func(c byte) bool { return c > ' ' && c < 0x7f && !isAlpha(c) && !isDigit(c) }
	case "space":
		class = func(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }
	case "upper":
		class = func(c byte) bool { return c >= 'A' && c <= 'Z' }
	case "xdigit":
		class = func(c byte) bool { return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
	}
	return class, end, true
}

func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }
