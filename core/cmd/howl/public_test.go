package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

const publicShell = `package pages

templ App(title, head string) {
	<html>
		<head>
			<title>{ title }</title>
			<link rel="icon" href={ router.Asset(ctx, "favicon.svg") }/>
			@router.Styles("app.css")
			@templ.JSONScript("howl-client", router.ClientConfig(ctx))
			<!--page-head-->
			@templ.Raw(head)
			<!--/page-head-->
		</head>
		<body>
			<main id="outlet" data-route={ router.Current(ctx) }>{ children... }</main>
		</body>
	</html>
}
`

const publicPage = `package pages

//howl:public

templ Head() {
	<title>Home</title>
	<meta name="description" content="What this is."/>
}

templ Page() {
	<img src="/static/a.webp" width="800" height="450" alt=""/>
	<script src="/static/x.js" defer></script>
}
`

func TestAPublicPageThatKeepsItsWordPasses(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": publicShell, "client/pages/index.templ": publicPage, "client/public/app.css": "body{}",
	})
	if result := runCheck(root, false); len(result.Diagnostics) != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

func TestPublicPageRules(t *testing.T) {
	var big strings.Builder
	for i := range 1000 {
		sum := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		big.WriteString(".x" + hex.EncodeToString(sum[:]) + "{}")
	}
	for rule, edit := range map[string]func(files map[string]string){
		"public-title":           func(f map[string]string) { cut(f, "index", "<title>Home</title>") },
		"public-description":     func(f map[string]string) { cut(f, "index", `<meta name="description" content="What this is."/>`) },
		"public-image-size":      func(f map[string]string) { cut(f, "index", ` height="450"`) },
		"public-image-alt":       func(f map[string]string) { cut(f, "index", ` alt=""`) },
		"public-blocking-script": func(f map[string]string) { cut(f, "index", " defer") },
		"public-remote-stylesheet": func(f map[string]string) {
			f["client/pages/index.templ"] = strings.Replace(publicPage, "<title>", `<link rel="stylesheet" href="https://fonts.example/css2"/><title>`, 1)
		},
		"public-wasm": func(f map[string]string) { f["client/pages/index.templ"] += "\nfunc Mount() {\n}\n" },
		"public-icon": func(f map[string]string) {
			cut(f, "app", `<link rel="icon" href={ router.Asset(ctx, "favicon.svg") }/>`)
		},
		"public-styles":          func(f map[string]string) { cut(f, "app", `@router.Styles("app.css")`) },
		"public-stylesheet-size": func(f map[string]string) { f["client/public/app.css"] = big.String() },
	} {
		files := map[string]string{
			"client/pages/app.templ": publicShell, "client/pages/index.templ": publicPage, "client/public/app.css": "body{}",
		}
		edit(files)
		result := runCheck(project(t, files), false)
		if _, ok := rules(result)[rule]; !ok || len(result.Diagnostics) != 1 {
			t.Errorf("want only %s, got %#v", rule, result.Diagnostics)
		}

		// The same page without the claim owes nobody anything.
		files["client/pages/index.templ"] = strings.Replace(files["client/pages/index.templ"], "//howl:public\n", "", 1)
		if result := runCheck(project(t, files), false); len(result.Diagnostics) != 0 {
			t.Errorf("%s: an unmarked page was held to it: %#v", rule, result.Diagnostics)
		}
	}
}

func TestAPublicStylesheetAnswersTheSizeRule(t *testing.T) {
	var big strings.Builder
	for i := range 1000 {
		sum := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		big.WriteString(".x" + hex.EncodeToString(sum[:]) + "{}")
	}
	root := project(t, map[string]string{
		"client/pages/app.templ": publicShell, "client/pages/index.templ": publicPage,
		"client/public/app.css": big.String(), "client/public/app.public.css": "body{}",
	})
	if result := runCheck(root, false); len(result.Diagnostics) != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

func cut(files map[string]string, page, text string) {
	name := "client/pages/" + page + ".templ"
	files[name] = strings.Replace(files[name], text, "", 1)
}
