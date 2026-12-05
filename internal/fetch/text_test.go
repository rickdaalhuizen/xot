package fetch_test

import (
	"strings"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/fetch"
)

func TestTextDropsScriptStyleNoscriptAndTemplateContentAndComments(t *testing.T) {
	in := `<html><head><style>p{color:red}</style><script>var x = "<p>no</p>";</script></head>` +
		`<body><noscript>hidden</noscript><template><b>tpl</b></template><!-- note --><p>kept</p></body></html>`
	if got := fetch.Text("text/html", []byte(in)); got != "kept" {
		t.Fatalf("Text() = %q, want %q", got, "kept")
	}
}

func TestTextDecodesEntitiesAndKeepsOneNewlinePerBlock(t *testing.T) {
	in := `<h1>Title</h1><p>Fish &amp; chips&nbsp;here</p><div>x</div><p>&Uuml;n&iuml;code &lt;ok&gt;</p>`
	want := "Title\nFish & chips here\nx\nÜnïcode <ok>"
	if got := fetch.Text("text/html; charset=utf-8", []byte(in)); got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
}

func TestTextCollapsesWhitespaceInsideAndAroundBlocks(t *testing.T) {
	in := "<p>  a \n\t  b </p>   \n  <p> c </p><br/>d"
	want := "a b\nc\nd"
	if got := fetch.Text("text/html", []byte(in)); got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
}

func TestTextCollapsesWhitespaceOfPlainTextToOneSpace(t *testing.T) {
	if got := fetch.Text("text/plain", []byte("a \n\t b\n\nc")); got != "a b c" {
		t.Fatalf("Text() = %q, want %q", got, "a b c")
	}
}

func TestTextReturnsJSONUnchanged(t *testing.T) {
	in := "{\"a\": [1, 2]}\n"
	for _, ct := range []string{"application/json", "application/problem+json; charset=utf-8"} {
		if got := fetch.Text(ct, []byte(in)); got != in {
			t.Fatalf("Text(%q) = %q, want the body unchanged", ct, got)
		}
	}
}

func TestTextReturnsEmptyForANonTextContentType(t *testing.T) {
	if got := fetch.Text("image/png", []byte("\x89PNG")); got != "" {
		t.Fatalf("Text() = %q, want empty", got)
	}
}

func TestTextTruncatesToTwentyThousandRunesOnARuneBoundary(t *testing.T) {
	in := strings.Repeat("é", 20001)
	got := fetch.Text("text/plain", []byte(in))
	if want := strings.Repeat("é", 20000); got != want {
		t.Fatalf("Text() has %d runes, want the first 20000 runes", len([]rune(got)))
	}
}
