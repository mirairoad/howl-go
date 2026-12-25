package runtime

import (
	"bytes"
	"io/fs"
	"strings"
	"testing"
)

func TestAppJSNoSPAUsesAttributePresence(t *testing.T) {
	source, err := fs.ReadFile(Assets(), "app.js")
	if err != nil {
		t.Fatal(err)
	}

	js := string(source)
	if !strings.Contains(js, `a.hasAttribute("data-no-spa")`) {
		t.Fatal("SPA opt-out must detect an empty boolean data-no-spa attribute")
	}
	if strings.Contains(js, "a.dataset.noSpa") {
		t.Fatal("truthiness check ignores data-no-spa with an empty value")
	}
}

func TestAppJSPassesStructuredRenderPayload(t *testing.T) {
	source, err := fs.ReadFile(Assets(), "app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(source)
	for _, want := range []string{"bootstrap: CONFIG.bootstrap", "routeData,", "JSON.stringify({"} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js does not pass %q to the wasm renderer", want)
		}
	}
}

// Comments are stripped a line at a time, with no parser, and that is only
// right while no template literal runs over a line end: a line of one that
// began with // would be text, not a comment. An odd number of backticks on a
// line is one that does.
func TestAppJSCanBeStrippedByLine(t *testing.T) {
	src, err := files.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range bytes.Split(withoutComments(src), []byte("\n")) {
		if bytes.Count(line, []byte("`"))%2 != 0 {
			t.Errorf("app.js:%d: a template literal spans lines: %s", i+1, line)
		}
	}
}

func TestServedAppJSKeepsItsLineNumbers(t *testing.T) {
	src, _ := files.ReadFile("app.js")
	got, err := fs.ReadFile(Assets(), "app.js")
	if err != nil {
		t.Fatal(err)
	}
	if a, b := bytes.Count(src, []byte("\n")), bytes.Count(got, []byte("\n")); a != b {
		t.Errorf("%d lines served, %d in the source: a browser's stack trace names the wrong one", b, a)
	}
	if len(got)*3 > len(src)*2 {
		t.Errorf("served %d bytes of %d: the comments are still in it", len(got), len(src))
	}
	st, err := fs.Stat(Assets(), "app.js")
	if err != nil || st.Size() != int64(len(got)) {
		t.Errorf("Stat says %v bytes (%v), the file has %d", st.Size(), err, len(got))
	}
}
