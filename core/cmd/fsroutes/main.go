// Command fsroutes turns a directory tree into a Go route table at build time.
//
//	client/pages/index.templ                   ->  /
//	client/pages/about/index.templ             ->  /about
//	client/pages/dashboard/metrics/index.templ ->  /dashboard/metrics
//	client/pages/blog/article_id.dyn.templ     ->  /blog/{article_id}
//
// Every .templ file is a route except two reserved basenames:
//
//	layout.templ         wraps its directory and everything below it
//	app.templ            the document shell, root only
//	*.component.templ    colocated markup, never a route
//
// These borrow howl's convention but WITHOUT the leading underscore: the Go
// toolchain ignores every file and directory whose name begins with "_", so
// `_layout.templ` would compile to `_layout_templ.go` and then be invisible to
// the compiler. Reserved basenames are the portable form.
//
// Behaviour is encoded in dot-separated modifiers on the file name:
//
//	index.templ                 a plain server-rendered route
//	index.client.templ          also renderable in the browser by the wasm build
//	article_id.dyn.templ        /{article_id} — a path parameter
//	article_id.dyn.client.templ both, in either order
//	print.bare.templ            skips the layout chain, keeps the document shell
//	embed.raw.templ             skips both: the page's markup is the whole reply
//
// Modifiers are suffixes, not prefixes, because Go ignores every file whose
// name begins with "_": `_index.templ` compiles to `_index_templ.go`, and the
// package then reports "no Go files". Brackets are out for the same class of
// reason — Go rejects "[" and "{" in file names ("invalid input file name")
// and in import paths ("malformed import path: invalid char"), so neither
// `[article_id].templ` nor `[article_id]/` can exist in a Go module. Dots are
// legal in both, which is why they carry the convention here.
//
// A `//howl:route` directive overrides the derived pattern outright when the
// filesystem cannot express what you need, and `//howl:cache 30s` lets the
// server reuse the page's rendered response for anonymous visitors.
// `//howl:public` marks a page strangers arrive at cold: its stylesheet goes
// into the document where that pays, and `howl check` holds it to the rules
// Lighthouse would.
//
// Two reserved names may sit alongside the page component in the same file:
//
//	templ Head()    merged into the document <head> — title, meta, link; or Head(d Data)
//	func Mount()    runs in the browser after this page's first paint
//	func Unmount()  runs just before this page's markup is replaced
//
// Mount takes no arguments and touches the DOM through client/dom, so the file
// needs no build tag and still compiles for the server.
//
// A route's component is whichever `templ Name()` or `templ Name(d Data)` (other
// than the reserved Head) its file declares first, so files sharing a directory
// (and therefore a Go package) just give their components different names. Data
// is the page's own type, filled by a loader: see router.View. Per-route metadata rides on
// directive comments rather than consts, for the same reason: two `const Title`
// in one package would not compile.
//
//	templ Article() { … }
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// directive returns the single capture of a //howl: comment, or "".
func directive(re *regexp.Regexp, src []byte) string {
	if m := re.FindSubmatch(src); m != nil {
		return string(m[1])
	}
	return ""
}

type route struct {
	Pattern   string
	Label     string
	Head      bool
	Mount     bool
	Unmount   bool
	Client    bool
	Data      string        // //howl:data — this route's own client-data endpoint
	Cache     time.Duration // //howl:cache — reuse the rendered response
	Public    bool          // //howl:public — a page strangers arrive at cold
	Bare      bool          // no layout chain
	Raw       bool          // no layout chain, no document shell
	File      string        // relative to pagesDir, for logging
	Dir       string        // directory relative to pagesDir; "" for root
	Component string        // the templ func declared in that file
	View      bool          // that func takes the page's Data
	HeadView  bool          // and so does Head
	Waiting   bool          // in a client section, but its data is not a Data yet
	Alias     string        // import alias; "" when it lives in the root package
	Import    string
	Layouts   []string
}

var (
	pkgRe = regexp.MustCompile(`(?m)^package\s+([A-Za-z_]\w*)`)
	// A page takes nothing, or its own Data and nothing else: that name is what
	// tells a page from a component somebody exported beside it.
	compRe    = regexp.MustCompile(`(?m)^templ\s+([A-Z]\w*)\s*\(\s*(\w+\s+Data)?\s*\)\s*\{`)
	headRe    = regexp.MustCompile(`(?m)^templ\s+Head\s*\(\s*(\w+\s+Data)?\s*\)\s*\{`)
	mountRe   = regexp.MustCompile(`(?m)^func\s+Mount\s*\(\s*\)\s*\{`)
	unmountRe = regexp.MustCompile(`(?m)^func\s+Unmount\s*\(\s*\)\s*\{`)
	// Directives attach to the file, not to a Go symbol, so several routes can
	// share one package without colliding.
	navRe   = regexp.MustCompile(`(?m)^//howl:nav\s*$`)
	routeRe = regexp.MustCompile(`(?m)^//howl:route\s+(\S+)\s*$`)
	// A `.client` route's own data endpoint. Without it every browser-rendered
	// route shares one payload, which is only workable while they all want the
	// same thing.
	dataRe = regexp.MustCompile(`(?m)^//howl:data\s+(\S+)\s*$`)
	// A page whose rendered response may be reused, for this long. Parsed
	// here rather than at startup so "30 s" is a build error, not a panic in
	// production.
	cacheRe = regexp.MustCompile(`(?m)^//howl:cache\s+(\S+)\s*$`)
	// On a layout: every page below it is drawn in the browser after the first.
	clientRe = regexp.MustCompile(`(?m)^//howl:client\s*$`)
	// A page whose first paint matters more than its second navigation. The
	// argument is captured only to be refused: `//howl:public 30s` is somebody
	// expecting a cache, and matching nothing would leave the page unmarked.
	publicRe = regexp.MustCompile(`(?m)^//howl:public\b[ \t]*(.*?)\s*$`)
)

const (
	layoutFile = "layout.templ"
	appFile    = "app.templ"
)

func main() {
	var pagesDir, modulePath, out, routerPkg string
	flag.StringVar(&pagesDir, "dir", "client/pages", "root of the page tree")
	flag.StringVar(&modulePath, "module", "github.com/mirairoad/howl-go/examples/toy_app/client/pages", "import path of -dir")
	flag.StringVar(&out, "out", "client/pages/fsroutes_gen.go", "file to write")
	flag.StringVar(&routerPkg, "router", "github.com/mirairoad/howl-go/core/router", "import path of the router package")
	flag.Parse()
	if modulePath == "" {
		log.Fatal("fsroutes: -module is required (the import path of -dir)")
	}

	routes, rootPkg, err := crawl(pagesDir, modulePath)
	if err != nil {
		log.Fatal(err)
	}
	// Two tables, one per build. Everything else in this program decides what
	// the routes are; this decides which build has to carry their markup.
	wasmOut := wasmFile(out)
	for path, wasm := range map[string]bool{out: false, wasmOut: true} {
		src, err := render(routes, rootPkg, pagesDir, routerPkg, wasm)
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(path, src, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	for _, r := range routes {
		extra := ""
		if r.Head {
			extra += " +head"
		}
		if r.Mount {
			extra += " +mount"
		}
		fmt.Printf("  %-24s %s%s\n", r.Pattern, filepath.Join(pagesDir, r.File), extra)
	}
	fmt.Printf("%d routes -> %s\n", len(routes), out)
	fmt.Printf("%d with markup for the browser -> %s\n", clientRoutes(routes), wasmOut)
	waiting := 0
	for _, r := range routes {
		if r.Waiting {
			waiting++
		}
	}
	if waiting > 0 {
		fmt.Printf("%d in a client section stay on the server until they take their Data as an argument\n", waiting)
	}
}

// wasmFile names the browser's table after the server's:
// fsroutes_gen.go -> fsroutes_wasm_gen.go. It keeps the _gen.go ending, which
// is how `howl dev` and `howl check` know a file is generated, and it must not
// end in _wasm.go: Go would read that as a GOARCH constraint of its own.
func wasmFile(out string) string {
	if stem, ok := strings.CutSuffix(out, "_gen.go"); ok {
		return stem + "_wasm_gen.go"
	}
	return strings.TrimSuffix(out, ".go") + "_wasm_gen.go"
}

func clientRoutes(routes []route) (n int) {
	for _, r := range routes {
		if r.Client {
			n++
		}
	}
	return n
}

func crawl(pagesDir, modulePath string) ([]route, string, error) {
	var routes []route
	rootPkg := ""

	err := filepath.WalkDir(pagesDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			// The Go tool ignores these anyway; never let them become routes.
			if path != pagesDir && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(name) != ".templ" || name == layoutFile {
			return nil
		}
		// Components are colocated markup, not destinations. Naming one
		// foo.component.templ keeps it beside the page that uses it without
		// accidentally publishing /foo.
		if strings.HasSuffix(name, ".component.templ") {
			return nil
		}

		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(pagesDir, filepath.Dir(path))
		if err != nil {
			return err
		}
		if rel == "." {
			rel = ""
		}
		if rel == "" {
			if m := pkgRe.FindSubmatch(src); m != nil {
				rootPkg = string(m[1])
			}
		}
		if name == appFile {
			return nil // the shell, not a route
		}

		// Head is a reserved component name, so it never becomes the page.
		comp, view := "", false
		for _, m := range compRe.FindAllSubmatch(src, -1) {
			if string(m[1]) != "Head" {
				comp, view = string(m[1]), len(m[2]) > 0
				break
			}
		}
		if comp == "" {
			return fmt.Errorf("%s: no `templ Name()` or `templ Name(d Data)` found (Head is reserved)", path)
		}

		relFile, _ := filepath.Rel(pagesDir, path)
		base := strings.TrimSuffix(name, ".templ")
		stem, mods, err := parseBase(base)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		pat, err := pattern(rel, stem, mods)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if m := routeRe.FindSubmatch(src); m != nil {
			pat = string(m[1]) // explicit override
		}
		var ttl time.Duration
		if raw := directive(cacheRe, src); raw != "" {
			ttl, err = time.ParseDuration(raw)
			if err != nil || ttl <= 0 {
				return fmt.Errorf("%s: //howl:cache %q is not a positive duration like 30s or 5m", path, raw)
			}
		}
		public := publicRe.FindSubmatch(src)
		if public != nil && len(public[1]) > 0 {
			return fmt.Errorf("%s: //howl:public takes no argument, got %q", path, public[1])
		}
		if public != nil && mods["raw"] {
			return fmt.Errorf("%s: a .raw page has no shell, so //howl:public has no stylesheet or <head> to act on", path)
		}
		if clientRe.Match(src) {
			return fmt.Errorf("%s: //howl:client marks a section, on its %s; for one page, name the file %s.client.templ", path, layoutFile, base)
		}
		head := headRe.FindSubmatch(src)
		headView := head != nil && len(head[1]) > 0
		if headView && !view {
			return fmt.Errorf("%s: Head takes the page's Data and the page, %s, does not", path, comp)
		}
		r := route{
			Pattern:   pat,
			Label:     label(rel, stem),
			Head:      head != nil,
			HeadView:  headView,
			Mount:     mountRe.Match(src),
			Unmount:   unmountRe.Match(src),
			Client:    mods["client"],
			Data:      directive(dataRe, src),
			Cache:     ttl,
			Public:    public != nil,
			Bare:      mods["bare"] || mods["raw"],
			Raw:       mods["raw"],
			File:      relFile,
			Dir:       rel,
			Component: comp,
			View:      view,
			Import:    modulePath,
		}
		if rel != "" {
			r.Import = modulePath + "/" + filepath.ToSlash(rel)
		}
		routes = append(routes, r)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if rootPkg == "" {
		return nil, "", fmt.Errorf("no package clause found at the root of %s", pagesDir)
	}

	// Static patterns before dynamic ones, so /blog/latest is registered ahead
	// of /blog/{article_id} and wins the lookup.
	sort.Slice(routes, func(i, j int) bool {
		di := strings.Contains(routes[i].Pattern, "{")
		dj := strings.Contains(routes[j].Pattern, "{")
		if di != dj {
			return dj
		}
		return routes[i].Pattern < routes[j].Pattern
	})

	// One alias per imported directory: several routes can share a package, and
	// two different directories can both be `package metrics`.
	aliases := map[string]string{}
	for i := range routes {
		if routes[i].Dir == "" {
			continue
		}
		a, ok := aliases[routes[i].Import]
		if !ok {
			a = fmt.Sprintf("p%d", len(aliases))
			aliases[routes[i].Import] = a
		}
		routes[i].Alias = a
	}

	// Layout chain: walk from the page's directory up to the root, collecting a
	// layout.templ at each level. Mirrors howl's discoverEngineChain; app.templ
	// is the document, applied separately, so it is not a stop condition.
	for i, r := range routes {
		if r.Bare {
			continue // .bare / .raw: the chain is dropped at generation time
		}
		var chain []string
		for dir := r.Dir; ; {
			if src, err := os.ReadFile(filepath.Join(pagesDir, dir, layoutFile)); err == nil {
				// A page that still reads its data from ctx would be drawn
				// empty in the browser, silently, so it stays the server's
				// until it names its Data.
				if clientRe.Match(src) && !r.Client {
					routes[i].Client, routes[i].Waiting = r.View, !r.View
				}
				qual := "Layout"
				if dir != "" {
					a, ok := aliases[modulePath+"/"+filepath.ToSlash(dir)]
					if !ok {
						return nil, "", fmt.Errorf("%s has a %s but no route, so nothing imports it", filepath.Join(pagesDir, dir), layoutFile)
					}
					qual = a + ".Layout"
				}
				chain = append([]string{qual}, chain...)
			}
			if dir == "" {
				break
			}
			if dir = filepath.Dir(dir); dir == "." {
				dir = ""
			}
		}
		routes[i].Layouts = chain
	}

	return routes, rootPkg, nil
}

// knownMods are the behaviours a file name may declare. Anything else is a
// typo, and a silently ignored typo here means a route that quietly loses a
// capability — so it is an error.
//
//	dyn     the segment is a {parameter}
//	client  the wasm build renders this route in the browser
//	bare    no layout chain (howl's skipInheritedLayouts)
//	raw     no layout chain and no document shell (howl's skipAppWrapper)
var knownMods = map[string]bool{"dyn": true, "client": true, "bare": true, "raw": true}

var modList = "dyn, client, bare, raw"

// parseBase splits "article_id.dyn.client" into the stem and its modifiers.
func parseBase(base string) (string, map[string]bool, error) {
	parts := strings.Split(base, ".")
	mods := map[string]bool{}
	for _, m := range parts[1:] {
		if !knownMods[m] {
			return "", nil, fmt.Errorf("unknown modifier %q (known: %s)", m, modList)
		}
		mods[m] = true
	}
	return parts[0], mods, nil
}

// pattern builds the URL from a directory and the file's stem. The "dyn"
// modifier turns a segment into a parameter; "index" contributes no segment of
// its own. Directory names carry modifiers too, so posts/id.dyn/ works.
func pattern(relDir, stem string, mods map[string]bool) (string, error) {
	var parts []string
	if relDir != "" {
		for _, seg := range strings.Split(filepath.ToSlash(relDir), "/") {
			s, m, err := parseBase(seg)
			if err != nil {
				return "", err
			}
			if m["dyn"] {
				s = "{" + s + "}"
			}
			parts = append(parts, s)
		}
	}
	if stem != "index" {
		if mods["dyn"] {
			stem = "{" + stem + "}"
		}
		parts = append(parts, stem)
	} else if mods["dyn"] {
		return "", fmt.Errorf("index cannot be dynamic; name the file after the parameter instead")
	}
	if len(parts) == 0 {
		return "/", nil
	}
	return "/" + strings.Join(parts, "/"), nil
}

// label is nav/tab text only — the document title comes from `templ Head()`.
func label(relDir, stem string) string {
	name := stem
	if stem == "index" {
		if relDir == "" {
			return "Home"
		}
		name, _, _ = parseBase(filepath.Base(relDir))
	}
	if name == "" {
		return "Page"
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// render writes one of the two tables.
//
// The server's has every route and everything about it. The browser's has
// every route too — the client lists them, layouts draw tab bars from them,
// Lookup has to find them — but the markup only of the routes the browser
// renders, the .client ones. A plain route is rendered by the server on every
// navigation; in the wasm build its Page was never called, and it was linked
// anyway, because one table named it and a linker cannot drop what a table
// names.
//
// That was the whole page tree. An application with 44 routes, two of them
// with a Mount and none of them .client, shipped the markup of all 44 and
// every component they use: 15.17 MB, 3.43 MB gzipped, to run two lifecycle
// hooks. With this table it is 8.89 MB and 2.36.
//
// A route with a Mount and no .client keeps the Mount and loses the markup:
// the hook repaints with components it imports itself, never with its own
// page.
func render(routes []route, rootPkg, pagesDir, routerPkg string, wasm bool) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tools/fsroutes. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "// Source of truth is the directory tree under %s.\n", pagesDir)
	if wasm {
		fmt.Fprintf(&b, "//\n// The browser's table: every route, and the markup of the .client ones only.\n")
		fmt.Fprintf(&b, "// The rest are rendered by the server and would only be dead weight in views.wasm.\n\n")
		fmt.Fprintf(&b, "//go:build js && wasm\n\n")
	} else {
		fmt.Fprintf(&b, "\n//go:build !(js && wasm)\n\n")
	}
	fmt.Fprintf(&b, "package %s\n\n", rootPkg)

	type row struct {
		route
		page, head, mount, unmount, layouts string
	}
	rows := make([]row, 0, len(routes))
	imports := map[string]string{}
	byAlias := packagesByAlias(routes)
	for _, r := range routes {
		qual := func(name string, present bool) string {
			if !present {
				return "nil"
			}
			if r.Alias != "" {
				imports[r.Alias] = r.Import
				return r.Alias + "." + name
			}
			return name
		}
		markup := !wasm || r.Client
		out := row{route: r, page: "nil", head: "nil", layouts: "nil"}
		out.mount, out.unmount = qual("Mount", r.Mount), qual("Unmount", r.Unmount)
		if markup {
			out.page, out.head = qual(r.Component, true), qual("Head", r.Head)
			if r.View {
				args := out.page
				if r.HeadView {
					args, out.head = args+", "+out.head, "nil"
				}
				out.page = "nil, View: router.ViewOf(" + args + ")"
			}
			if len(r.Layouts) > 0 {
				out.layouts = "[]router.Wrapper{" + strings.Join(r.Layouts, ", ") + "}"
				// A layout lives in an ancestor's package, which may be one no
				// route that is kept would otherwise import.
				for _, l := range r.Layouts {
					if alias, _, ok := strings.Cut(l, "."); ok {
						imports[alias] = byAlias[alias]
					}
				}
			}
		}
		rows = append(rows, out)
	}
	aliasList := make([]string, 0, len(imports))
	for a := range imports {
		aliasList = append(aliasList, a)
	}
	sort.Strings(aliasList)

	fmt.Fprintf(&b, "import (\n\t%q\n", routerPkg)
	for _, a := range aliasList {
		fmt.Fprintf(&b, "\t%s %q\n", a, imports[a])
	}
	fmt.Fprintf(&b, ")\n\n")

	fmt.Fprintf(&b, "// FsClientRoutes is the route table derived from the page tree.\n")
	fmt.Fprintf(&b, "func FsClientRoutes() []router.Route {\n\treturn []router.Route{\n")
	for _, r := range rows {
		data := ""
		if r.Data != "" {
			data = fmt.Sprintf(", Data: %q", r.Data)
		}
		if r.Cache > 0 {
			// Nanoseconds, so the table needs no time import; the comment is
			// for whoever reads the generated file.
			data += fmt.Sprintf(", Cache: %d /* %s */", int64(r.Cache), r.Cache)
		}
		if r.Public {
			data += ", Public: true"
		}
		fmt.Fprintf(&b, "\t\t{Pattern: %q, Label: %q, Page: %s, Head: %s, Mount: %s, Unmount: %s, Layouts: %s, Client: %t, Raw: %t%s},\n",
			r.Pattern, r.Label, r.page, r.head, r.mount, r.unmount, r.layouts, r.Client, r.Raw, data)
	}
	fmt.Fprintf(&b, "\t}\n}\n")

	return format.Source(b.Bytes())
}

// packagesByAlias is the import path behind each alias. A layout is named
// through the alias of the route whose directory it sits in.
func packagesByAlias(routes []route) map[string]string {
	out := map[string]string{}
	for _, r := range routes {
		if r.Alias != "" {
			out[r.Alias] = r.Import
		}
	}
	return out
}
