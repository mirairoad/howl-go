package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/a-h/templ"

	"github.com/mirairoad/howl-go/core/mw"
	"github.com/mirairoad/howl-go/core/router"
)

// ---------------------------------------------------------------------------
// Public pages: the stylesheet in the document
//
// A linked stylesheet holds the first paint for a second round trip, and a
// stranger on a phone pays it before seeing anything. A `//howl:public` route
// carries the sheet in the document instead, and router.Styles — called once,
// by the shell — is where the two cases meet.
// ---------------------------------------------------------------------------

type inlined struct {
	css  string // "" means link it
	rest bool   // css is name's .public sheet; name itself follows after load
}

// withStyles lets router.Styles inline on this render, or leaves ctx alone and
// every sheet a link.
//
// Two cases stay links on purpose. Under a watched directory `howl dev` swaps a
// changed stylesheet by its <link>, and an inline copy would have nothing to
// swap. And a <style> the Content-Security-Policy refuses is a page with no CSS
// at all — in production only, since dev never inlines — so the policy already
// on the response is read rather than trusted to allow it.
func (a *App) withStyles(ctx context.Context, rt router.Route, h http.Header) context.Context {
	if a.static.Reload {
		return ctx
	}
	nonce := templ.GetNonce(ctx)
	if nonce == "" {
		nonce = mw.Nonce(ctx)
	}
	if policies := h.Values("Content-Security-Policy"); len(policies) > 0 {
		if nonce != "" && rt.Cache > 0 {
			return ctx // the stored page would carry the first visitor's nonce
		}
		for _, p := range policies {
			if !allowsInlineStyle(p, nonce) {
				// Said out loud, because nothing else would: the page works, it
				// is just no faster than before it was marked.
				a.refused.Do(func() {
					a.Log().Warn("//howl:public pages keep their stylesheet a link: the Content-Security-Policy refuses an inline <style>",
						slog.String("route", rt.Pattern),
						slog.String("fix", "add 'nonce-{nonce}' to style-src in mw.CSP"))
				})
				return ctx
			}
		}
	}
	if nonce != "" {
		ctx = templ.WithNonce(ctx, nonce)
	}
	return router.WithStyles(ctx, a.inline)
}

// allowsInlineStyle reports whether a policy applies a <style nonce=nonce>. The
// first of these directives present decides, and a nonce or a hash in it turns
// 'unsafe-inline' off.
func allowsInlineStyle(policy, nonce string) bool {
	for _, name := range []string{"style-src-elem", "style-src", "default-src"} {
		for _, directive := range strings.Split(policy, ";") {
			f := strings.Fields(directive)
			if len(f) == 0 || !strings.EqualFold(f[0], name) {
				continue
			}
			unsafe, strict := false, false
			for _, src := range f[1:] {
				switch lower := strings.ToLower(src); {
				case nonce != "" && src == "'nonce-"+nonce+"'":
					return true
				case lower == "'unsafe-inline'":
					unsafe = true
				case strings.HasPrefix(lower, "'nonce-"), strings.HasPrefix(lower, "'sha"):
					strict = true
				}
			}
			return unsafe && !strict
		}
	}
	return true
}

// inline is the router.StyleResolver. app.public.css beside app.css is the
// author saying which rules the first paint needs, so it is taken at any size;
// without one, app.css itself goes in if it is small enough to be worth it.
//
// Kept per name for the life of the App: the files cannot change without
// Reload, and the names are the ones the shell spells out.
func (a *App) inline(name string) (string, bool) {
	if v, ok := a.inlined.Load(name); ok {
		in := v.(inlined)
		return in.css, in.rest
	}
	var in inlined
	ext := path.Ext(name)
	if e, err := a.static.load(strings.TrimSuffix(name, ext) + ".public" + ext); err == nil {
		in = inlined{css: inlineCSS(name, string(e.raw)), rest: true}
	}
	if in.css == "" {
		in = inlined{}
		if e, err := a.static.load(name); err == nil && transferred(e) <= router.InlineMax {
			in.css = inlineCSS(name, string(e.raw))
		}
	}
	a.inlined.Store(name, in)
	return in.css, in.rest
}

func transferred(e *entry) int {
	if e.gz != nil {
		return len(e.gz)
	}
	return len(e.raw)
}

// cssURL matches a whole url(…), quoted strings included, so a url() inside a
// data: URI is part of that URI rather than a reference of its own.
var cssURL = regexp.MustCompile(`(?i)url\(\s*(?:"([^"]*)"|'([^']*)'|([^"')\s]+))\s*\)`)

// inlineCSS is the sheet as it can stand in a document at any URL, or "" when
// it cannot. A relative url() resolves against the stylesheet, and against the
// page once the rules are in the page, so it is rewritten to where it pointed.
//
// The three it refuses: @import and image-set() name files in bare strings this
// does not parse, and "</style" would end the element early.
func inlineCSS(name, css string) string {
	lower := strings.ToLower(css)
	for _, no := range []string{"@import", "image-set(", "</style"} {
		if strings.Contains(lower, no) {
			return ""
		}
	}
	return cssURL.ReplaceAllStringFunc(css, func(ref string) string {
		m := cssURL.FindStringSubmatch(ref)
		target := m[1] + m[2] + m[3]
		u, err := url.Parse(target)
		if err != nil || u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasPrefix(target, "/") {
			return ref
		}
		return `url("/static/` + path.Join(path.Dir(name), target) + `")`
	})
}
