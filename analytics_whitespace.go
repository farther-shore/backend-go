package backend

import "strings"

// trimJSWhitespace uses ECMAScript's WhiteSpace and LineTerminator set.
// In particular U+0085 is retained and U+FEFF is removed.
func trimJSWhitespace(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		switch r {
		case '\u0009', '\u000a', '\u000b', '\u000c', '\u000d', '\u0020', '\u00a0', '\u1680',
			'\u2000', '\u2001', '\u2002', '\u2003', '\u2004', '\u2005', '\u2006', '\u2007', '\u2008', '\u2009', '\u200a',
			'\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
			return true
		default:
			return false
		}
	})
}
