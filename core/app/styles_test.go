package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/a-h/templ"

	"github.com/mirairoad/howl-go/core/mw"
	"github.com/mirairoad/howl-go/core/router"
)

const small = `body{color:red}.a{background:url(img/a.png)}`

func styledShell(title, head string) templ.Component {
	return comp(func(ctx context.Context, w io.Writer) error {
		if err := router.Styles("app.css").Render(ctx, w); err != nil {
			return err
		}
		return templ.GetChildren(ctx).Render(ctx, w)
	})
}

// styled serves / as a public page and /in as an ordinary one.
func styled(files fstest.MapFS, public router.Route, use ...mw.Middleware) *App {
	page := func() templ.Component { return text("<p>hi</p>") }
	public.Pattern, public.Label, public.Page, public.Public = "/", "Home", page, true
	return New(Config{
		Routes: []router.Route{public, {Pattern: "/in", Label: "In", Page: page}},
		Shell:  styledShell, Public: files, Use: use,
	})
}

// incompressible is css no gzip will fit under router.InlineMax.
func incompressible() []byte {
	var b strings.Builder
	for i, x := 0, uint32(1); i < 8000; i++ {
		x = x*1664525 + 1013904223
		b.WriteString(".c" + string(rune('a'+x>>27%26)) + "{top:" + time.Duration(x).String() + "}")
	}
	return []byte(b.String())
}

func body(t *testing.T, a *App, target string) string {
	t.Helper()
	return get(a.Handler(), target, nil).Body.String()
}

func TestPublicPageCarriesItsStylesheet(t *testing.T) {
	a := styled(fstest.MapFS{"app.css": {Data: []byte(small)}}, router.Route{})

	got := body(t, a, "/")
	if want := `<style>body{color:red}.a{background:url("/static/img/a.png")}</style>`; !strings.Contains(got, want) {
		t.Errorf("public page: %s\nwant %s", got, want)
	}
	if strings.Contains(got, "<link") {
		t.Errorf("the sheet is in the document and linked as well: %s", got)
	}
	if got := body(t, a, "/in"); strings.Contains(got, "<style") || !strings.Contains(got, `<link rel="stylesheet" href="/static/app.`) {
		t.Errorf("an ordinary page should link: %s", got)
	}
}

func TestALargeSheetIsLinkedUnlessItHasAPublicOne(t *testing.T) {
	files := fstest.MapFS{"app.css": {Data: incompressible()}}
	if got := body(t, styled(files, router.Route{}), "/"); strings.Contains(got, "<style") {
		t.Errorf("%d bytes of CSS went into the document", len(got))
	}

	files["app.public.css"] = &fstest.MapFile{Data: []byte(small)}
	got := body(t, styled(files, router.Route{}), "/")
	if !strings.Contains(got, "<style>body{color:red}") {
		t.Errorf("app.public.css was not inlined: %s", got)
	}
	if !regexp.MustCompile(`<link rel="stylesheet" media="not all" data-howl-late href="/static/app\.[0-9a-f]{8}\.css"/><noscript><link rel="stylesheet" href="/static/app\.`).MatchString(got) {
		t.Errorf("app.css does not follow it, for scripts and without: %s", got)
	}
	if got := body(t, styled(files, router.Route{}), "/in"); strings.Contains(got, "data-howl-late") || strings.Contains(got, "<style") {
		t.Errorf("an ordinary page was given the public sheet: %s", got)
	}
}

// A refused <style> is a page with no CSS at all, and nothing in development
// would have shown it.
func TestInlineStylesObeyTheContentSecurityPolicy(t *testing.T) {
	files := fstest.MapFS{"app.css": {Data: []byte(small)}}
	for _, c := range []struct {
		policy string
		cache  time.Duration
		inline bool
	}{
		{"", 0, true},
		{"img-src 'self'", 0, true},
		{"default-src 'self'", 0, false},
		{"default-src 'self'; style-src 'self' 'unsafe-inline'", 0, true},
		{"default-src 'self' 'nonce-{nonce}'", 0, true},
		{"default-src 'self'; script-src 'self' 'nonce-{nonce}'", 0, false},
		{"default-src 'nonce-{nonce}'; style-src 'self'", 0, false},
		{"style-src 'unsafe-inline' 'sha256-abc'", 0, false},
		// The stored page would hand every visitor the first one's nonce.
		{"default-src 'self' 'nonce-{nonce}'", time.Minute, false},
	} {
		a := styled(files, router.Route{Cache: c.cache}, mw.CSP{Policy: c.policy}.Handler)
		rec := get(a.Handler(), "/", nil)
		if got := strings.Contains(rec.Body.String(), "<style"); got != c.inline {
			t.Errorf("%q cache=%v: inlined %v, want %v", c.policy, c.cache, got, c.inline)
		}
		if c.inline && strings.Contains(c.policy, "{nonce}") {
			m := regexp.MustCompile(`<style nonce="([^"]+)">`).FindStringSubmatch(rec.Body.String())
			if m == nil || !strings.Contains(rec.Header().Get("Content-Security-Policy"), m[1]) {
				t.Errorf("the <style> does not carry the policy's nonce: %v", m)
			}
		}
	}
}

// Nothing about a refused sheet shows: the page renders as it did before it was
// marked. So the server says it, once, and says nothing where nothing is wrong.
func TestARefusedInlineStyleIsLoggedOnce(t *testing.T) {
	for policy, want := range map[string]int{"style-src 'self'": 1, "style-src 'nonce-{nonce}'": 0} {
		var log bytes.Buffer
		a := styled(fstest.MapFS{"app.css": {Data: []byte(small)}}, router.Route{}, mw.CSP{Policy: policy}.Handler)
		a.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
		for range 3 {
			body(t, a, "/")
		}
		if got := strings.Count(log.String(), "Content-Security-Policy"); got != want {
			t.Errorf("%q: logged %d times, want %d: %s", policy, got, want, log.String())
		}
	}
}

// howl dev swaps a changed stylesheet by its <link>.
func TestDevKeepsTheLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.css"), []byte(small), 0o644); err != nil {
		t.Fatal(err)
	}
	a := New(Config{PublicDir: dir, Shell: styledShell, Routes: []router.Route{
		{Pattern: "/", Public: true, Page: func() templ.Component { return text("") }}}})
	if got := body(t, a, "/"); strings.Contains(got, "<style") {
		t.Errorf("inlined under a watched directory: %s", got)
	}
}

func TestInlineCSSReferences(t *testing.T) {
	for in, want := range map[string]string{
		`url(a.png)`:                     `url("/static/css/a.png")`,
		`url( "../f/b.woff2?v=1" )`:      `url("/static/f/b.woff2?v=1")`,
		`url('/static/c.png')`:           `url('/static/c.png')`,
		`url(https://cdn.example/d.png)`: `url(https://cdn.example/d.png)`,
		`url(//cdn.example/d.png)`:       `url(//cdn.example/d.png)`,
		`url(#clip)`:                     `url(#clip)`,
		// The inner url() belongs to the image, not to the stylesheet.
		`url("data:image/svg+xml,<svg fill='url(%23g)'/>")`: `url("data:image/svg+xml,<svg fill='url(%23g)'/>")`,
		`@import "reset.css";`:                              ``,
		`a{b:image-set("x.png" 1x)}`:                        ``,
		`/*</STYLE>*/`:                                      ``,
	} {
		if got := inlineCSS("css/site.css", in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

// The exported directory has to work behind a file server that knows nothing
// about content hashes: every asset a page names is a file in it.
func TestExportWritesTheFilesItsPagesName(t *testing.T) {
	dir := t.TempDir()
	a := styled(fstest.MapFS{
		"app.css": {Data: incompressible()}, "img/a.png": {Data: []byte("png")}, "app.css.0011223344556677.br": {Data: []byte("br")},
	}, router.Route{})
	if err := a.Export(dir); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{"index.html", "in/index.html"} {
		html, err := os.ReadFile(filepath.Join(dir, page))
		if err != nil {
			t.Fatal(err)
		}
		refs := regexp.MustCompile(`href="(/static/[^"]+)"`).FindAllSubmatch(html, -1)
		if len(refs) == 0 {
			t.Errorf("%s names no asset", page)
		}
		for _, m := range refs {
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(string(m[1])))); err != nil {
				t.Errorf("%s names %s, which was not written", page, m[1])
			}
		}
	}
	for name, want := range map[string]bool{"app.css": true, "app.js": true, "img/a.png": true, "app.css.0011223344556677.br": false} {
		if _, err := os.Stat(filepath.Join(dir, "static", filepath.FromSlash(name))); (err == nil) != want {
			t.Errorf("static/%s written: %v, want %v", name, err == nil, want)
		}
	}
}
