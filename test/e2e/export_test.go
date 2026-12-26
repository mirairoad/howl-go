package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/mirairoad/howl-go/examples/toy_app/boot"
)

// A static export behind net/http's file server, which is as plain as a host
// gets: it knows nothing of X-Partial, and sends /about to /about/ because the
// page is a folder. Every click used to load a document, having fetched that
// same document and thrown it away.
func TestAStaticExportNavigatesWithoutReloading(t *testing.T) {
	a, _ := boot.New()
	dir := t.TempDir()
	if err := a.Export(dir); err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer host.Close()
	ctx, cancel := browser(t)
	defer cancel()

	must(t, ctx, chromedp.Navigate(host.URL+"/"), chromedp.Evaluate(`window.mark = 1`, nil))
	rec := record(ctx, host.URL)
	must(t, ctx,
		chromedp.Click(`header a[href="/about"], nav a[href="/about"]`),
		chromedp.Poll(`document.getElementById("outlet").dataset.route === "/about"`, nil),
	)

	var path, title string
	var mark, shells int
	look := func() {
		t.Helper()
		must(t, ctx,
			chromedp.Location(&path),
			chromedp.Title(&title),
			chromedp.Evaluate(`window.mark ?? 0`, &mark),
			chromedp.Evaluate(`document.querySelectorAll("#outlet, a.brand").length`, &shells),
		)
	}
	look()
	if path != host.URL+"/about" || title != "How the routing works — toy app" {
		t.Errorf("at %s, titled %q", path, title)
	}
	if mark != 1 {
		t.Error("the click loaded a new document")
	}
	if shells != 2 {
		t.Errorf("%d shell elements, want one brand and one outlet: the page arrived with its shell round it", shells)
	}
	var got []string
	for _, line := range rec.markup() {
		if !strings.Contains(line, "/static/") {
			got = append(got, line)
		}
	}
	// The redirect's second half is reported without its headers.
	if want := "GET /about (fragment)\nGET /about/"; strings.Join(got, "\n") != want {
		t.Errorf("asked for\n%s\nwant the page once, through the host's redirect:\n%s", strings.Join(got, "\n"), want)
	}

	// Back, to an address the document itself was loaded from.
	must(t, ctx,
		chromedp.NavigateBack(),
		chromedp.Poll(`document.getElementById("outlet").dataset.route === "/"`, nil),
	)
	look()
	if mark != 1 || path != host.URL+"/" {
		t.Errorf("Back: at %s, same document %v", path, mark == 1)
	}
}
