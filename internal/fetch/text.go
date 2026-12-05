package fetch

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const maxTextRunes = 20000

var skippedElements = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"template": true,
}

var blockElements = map[string]bool{
	"p":          true,
	"div":        true,
	"br":         true,
	"li":         true,
	"h1":         true,
	"h2":         true,
	"h3":         true,
	"h4":         true,
	"h5":         true,
	"h6":         true,
	"tr":         true,
	"section":    true,
	"article":    true,
	"header":     true,
	"footer":     true,
	"pre":        true,
	"blockquote": true,
}

func htmlText(body []byte) string {
	z := html.NewTokenizer(bytes.NewReader(body))
	var runes []rune
	skipDepth := 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return collapse(runes)
		case html.TextToken:
			if skipDepth == 0 {
				runes = appendSpaced(runes, string(z.Text()))
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if skippedElements[tag] {
				if tt == html.StartTagToken {
					skipDepth++
				} else if tt == html.EndTagToken && skipDepth > 0 {
					skipDepth--
				}
			}
			if skipDepth == 0 && blockElements[tag] {
				runes = append(runes, '\n')
			}
		}
	}
}

// appendSpaced maps every whitespace rune to a space so that only block markers become newlines.
func appendSpaced(runes []rune, s string) []rune {
	for _, r := range s {
		if unicode.IsSpace(r) {
			r = ' '
		}
		runes = append(runes, r)
	}
	return runes
}

func collapse(runes []rune) string {
	var b strings.Builder
	var pending rune
	for _, r := range runes {
		switch {
		case r == '\n':
			pending = '\n'
		case r == ' ':
			if pending == 0 {
				pending = ' '
			}
		default:
			if b.Len() > 0 && pending != 0 {
				b.WriteRune(pending)
			}
			pending = 0
			b.WriteRune(r)
		}
	}
	return b.String()
}

func truncateRunes(s string) string {
	if utf8.RuneCountInString(s) <= maxTextRunes {
		return s
	}
	return string([]rune(s)[:maxTextRunes])
}
