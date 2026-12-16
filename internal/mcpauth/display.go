package mcpauth

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

const (
	// maxDisplayNameRunes keeps the redirect host and the buttons above the
	// fold on a phone, however long the client's name is.
	maxDisplayNameRunes = 80
	// maxCombiningMarks caps the marks stacked on one character: real scripts
	// stack a few, "Zalgo" text stacks enough to paint over the lines around it.
	maxCombiningMarks = 4
	// ellipsis ends a name cut to maxDisplayNameRunes.
	ellipsis = "\u2026"
)

// displayClientName makes a client's self-chosen name safe to show next to
// its redirect host. It drops what can disguise text: bidi overrides and
// isolates, zero-width and other format characters, invisible fillers,
// private-use characters and invalid UTF-8. It turns controls and runs of
// spaces into one space, caps stacked marks, and cuts the name to
// maxDisplayNameRunes. The result is empty when nothing visible is left: no
// letter, digit, punctuation or symbol besides blanks and combining marks.
func displayClientName(s string) string {
	var b strings.Builder

	space, marks := false, 0

	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case unicode.IsSpace(r) || unicode.Is(unicode.Cc, r):
			space, marks = b.Len() > 0, 0
			continue
		case unicode.In(r, unicode.Cf, unicode.Co, unicode.Other_Default_Ignorable_Code_Point):
			continue
		case unicode.In(r, unicode.Mn, unicode.Me):
			if marks >= maxCombiningMarks {
				continue
			}

			marks++
		default:
			marks = 0
		}

		if space {
			b.WriteByte(' ')

			space = false
		}

		b.WriteRune(r)
	}

	name := b.String()
	if !strings.ContainsFunc(name, isVisibleRune) {
		return ""
	}

	return truncateRunes(name, maxDisplayNameRunes)
}

// brailleBlank is the one symbol that draws nothing: the braille pattern with no dots.
const brailleBlank = '\u2800'

// isVisibleRune reports whether r draws something of its own: a letter,
// digit, punctuation or symbol. Marks only decorate another character.
func isVisibleRune(r rune) bool {
	return r != brailleBlank && unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S)
}

// truncateRunes cuts s to at most n runes, the last being an ellipsis when
// s was longer.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}

	return strings.TrimRightFunc(string([]rune(s)[:n-1]), unicode.IsSpace) + ellipsis
}

// displayInitial is the first letter or digit of name, in upper case, which
// stands in for the client's logo; empty when name has none.
func displayInitial(name string) string {
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return string(unicode.ToUpper(r))
		}
	}

	return ""
}

// redirectDisplayHost names where a redirect leads, for people: the host of
// an http(s) URI, scheme://host of a private-use one, whose scheme names the
// app as much as its host does, or the scheme alone when it has no host. The
// host is always ASCII (see asciiHost).
func redirectDisplayHost(u *url.URL) string {
	host := asciiHost(u.Hostname())

	switch {
	case u.Scheme == schemeHTTPS || u.Scheme == schemeHTTP:
		return host
	case host != "":
		return u.Scheme + "://" + host
	default:
		return u.Scheme
	}
}

// asciiHost writes host in lower-case ASCII, in punycode when it holds other
// characters, so a look-alike letter cannot pass for another host. Redirect
// URIs with a non-ASCII host are refused before any page shows one; this is
// the last guard. A host IDNA refuses is shown with Go escapes.
func asciiHost(host string) string {
	if isASCII(host) {
		return strings.ToLower(host)
	}

	if a, err := idna.Lookup.ToASCII(host); err == nil && isASCII(a) {
		return a
	}

	q := strconv.QuoteToASCII(host)

	return q[1 : len(q)-1]
}
