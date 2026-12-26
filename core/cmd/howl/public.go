package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mirairoad/howl-go/core/router"
)

// ---------------------------------------------------------------------------
// //howl:public — the pages strangers arrive at cold
//
// Marking a page is a claim about it: that its first paint matters and that a
// search engine should find it. These rules hold the page to the claim, and
// only pages that make it — a dashboard behind a sign-in owes nobody a meta
// description.
//
// Each one is an audit Lighthouse takes points for, with what it cost when
// measured on a page that was otherwise perfect. What they see is the page's
// own file: an <img> inside a shared component is out of reach here, and
// `make lighthouse` is what looks at the rendered page.
// ---------------------------------------------------------------------------

var (
	publicRe      = regexp.MustCompile(`(?m)^//howl:public\b`)
	pageHeadRe    = regexp.MustCompile(`(?ms)^templ\s+Head\s*\([^)]*\)\s*\{(.*?)^\}`)
	descriptionRe = regexp.MustCompile(`(?i)<meta\s[^>]*name="description"`)
	imgRe         = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	scriptSrcRe   = regexp.MustCompile(`(?is)<script\b[^>]*\bsrc=[^>]*>`)
	unblockedRe   = regexp.MustCompile(`(?i)\s(async|defer|type="module")`)
	remoteSheetRe = regexp.MustCompile(`(?is)<link\b[^>]*\bhref="(?:https?:)?//[^>]*>`)
	iconRe        = regexp.MustCompile(`(?is)<link\b[^>]*\brel="(?:shortcut )?icon"`)
	stylesCallRe  = regexp.MustCompile(`@router\.Styles\(([^)]*)\)`)
	quotedRe      = regexp.MustCompile(`"([^"]+)"`)
	hookRe        = regexp.MustCompile(`(?m)^func\s+(?:Mount|Unmount)\s*\(\s*\)\s*\{`)
)

func lintPublic(root string, files []sourceFile) []Diagnostic {
	var out []Diagnostic
	// The shell above a public page, by its directory: a repository can hold
	// several applications, and only the ones with a public page are asked.
	shells := map[string]sourceFile{}
	for _, f := range files {
		if path.Base(f.Rel) == "app.templ" {
			shells[path.Dir(f.Rel)] = f
		}
	}
	asked := map[string]bool{}

	for _, f := range files {
		if !strings.HasSuffix(f.Rel, ".templ") || !publicRe.Match(f.Body) {
			continue
		}
		out = append(out, lintPublicPage(f)...)
		for dir := path.Dir(f.Rel); ; dir = path.Dir(dir) {
			if shell, ok := shells[dir]; ok && !asked[dir] {
				asked[dir] = true
				out = append(out, lintPublicShell(root, shell)...)
			}
			if dir == "." || dir == "/" {
				break
			}
		}
	}
	return out
}

func lintPublicPage(f sourceFile) []Diagnostic {
	var out []Diagnostic
	body := []byte(stripHTMLComments(string(f.Body)))
	report := func(at int, rule, level, message, fix string) {
		line := 0
		if at >= 0 {
			line = lineAt(body, at)
		}
		out = append(out, Diagnostic{File: f.Rel, Line: line, Rule: rule, Level: level, Message: message, Fix: fix})
	}

	head := pageHeadRe.FindSubmatch(body)
	if head == nil || !bytes.Contains(head[1], []byte("<title")) {
		report(-1, "public-title", "error",
			"a //howl:public page has no <title> of its own; search results and tabs show the route's label",
			"add templ Head() { <title>…</title> <meta name=\"description\" content=\"…\"/> }")
	}
	if head == nil || !descriptionRe.Match(head[1]) {
		report(-1, "public-description", "error",
			"a //howl:public page has no meta description (Lighthouse SEO: 100 → 90)",
			"add <meta name=\"description\" content=\"…\"/> to templ Head()")
	}

	for _, m := range imgRe.FindAllIndex(body, -1) {
		tag := string(body[m[0]:m[1]])
		if strings.Contains(tag, "...") {
			continue // spread attributes: whatever is missing may be in there
		}
		if !hasAttr(tag, "width") || !hasAttr(tag, "height") {
			report(m[0], "public-image-size", "warning",
				"an <img> without width and height moves everything below it when it loads (layout shift is 25% of the performance score)",
				"set width and height to the file's own pixels, and let CSS size it: width:100%; height:auto")
		}
		if !hasAttr(tag, "alt") {
			report(m[0], "public-image-alt", "error",
				"an <img> without alt is invisible to a screen reader and to image search",
				"describe it in alt=\"…\", or alt=\"\" if it is decoration")
		}
	}

	for _, m := range scriptSrcRe.FindAllIndex(body, -1) {
		if !unblockedRe.Match(body[m[0]:m[1]]) {
			report(m[0], "public-blocking-script", "warning",
				"this <script> holds the first paint until it has downloaded and run (one tag manager: 0.9 s → 2.0 s)",
				"add defer or async, or load it after the page has")
		}
	}
	for _, m := range remoteSheetRe.FindAllIndex(body, -1) {
		if strings.Contains(string(body[m[0]:m[1]]), `rel="stylesheet"`) {
			report(m[0], "public-remote-stylesheet", "warning",
				"a stylesheet on another origin holds the first paint for a second DNS, TCP and TLS (Google Fonts: 0.9 s → 1.6 s)",
				"serve the .woff2 from client/public with your own @font-face, font-display: swap and a preload")
		}
	}

	hook := hookRe.FindIndex(body)
	if strings.Contains(path.Base(f.Rel), ".client.") || hook != nil {
		at := -1
		if hook != nil {
			at = hook[0]
		}
		report(at, "public-wasm", "warning",
			"a //howl:public page that needs the wasm binary: megabytes on a stranger's connection, and the main thread blocked while it compiles",
			"use an island for the interactive part, and drop .client and Mount from this page")
	}
	return out
}

func lintPublicShell(root string, f sourceFile) []Diagnostic {
	var out []Diagnostic
	body := stripHTMLComments(string(f.Body))
	public := filepath.Join(root, filepath.FromSlash(path.Dir(path.Dir(f.Rel))), "public")

	if _, err := os.Stat(filepath.Join(public, "favicon.ico")); err != nil && !iconRe.MatchString(body) {
		out = append(out, Diagnostic{File: f.Rel, Rule: "public-icon", Level: "warning",
			Message: "the shell names no icon, so every browser asks for /favicon.ico and logs a 404 (Lighthouse best practices: 100 → 96)",
			Fix:     `<link rel="icon" type="image/svg+xml" href={ router.Asset(ctx, "favicon.svg") }/>`})
	}

	calls := stylesCallRe.FindAllStringSubmatch(body, -1)
	if len(calls) == 0 {
		return append(out, Diagnostic{File: f.Rel, Rule: "public-styles", Level: "warning",
			Message: "the shell links its stylesheets itself, so //howl:public cannot put them in the document",
			Fix:     `replace <link rel="stylesheet" …> with @router.Styles("app.css")`})
	}
	for _, call := range calls {
		for _, name := range quotedRe.FindAllStringSubmatch(call[1], -1) {
			file := filepath.Join(public, filepath.FromSlash(name[1]))
			ext := filepath.Ext(file)
			critical := strings.TrimSuffix(name[1], ext) + ".public" + ext
			if _, err := os.Stat(strings.TrimSuffix(file, ext) + ".public" + ext); err == nil {
				continue
			}
			css, err := os.ReadFile(file)
			if err != nil {
				continue // the framework's own sheet, or one a build step has yet to write
			}
			if n := gzipped(css); n > router.InlineMax {
				out = append(out, Diagnostic{File: f.Rel, Rule: "public-stylesheet-size", Level: "warning",
					Message: fmt.Sprintf("%s is %d kB gzipped, too big to put in the document, so it holds every //howl:public page's first paint", name[1], n>>10),
					Fix:     fmt.Sprintf("build client/public/%s from the public pages only; it is inlined and %s follows after the paint", critical, name[1])})
			}
		}
	}
	return out
}

func hasAttr(tag, name string) bool {
	return regexp.MustCompile(`(?i)\s` + name + `\s*=`).MatchString(tag)
}

func gzipped(b []byte) int {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write(b) //nolint:errcheck // a bytes.Buffer never fails a write
	zw.Close()  //nolint:errcheck
	return buf.Len()
}
