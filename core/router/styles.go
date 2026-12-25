package router

import (
	"context"
	"html"
	"io"

	"github.com/a-h/templ"
)

// InlineMax is the largest stylesheet, gzipped, worth writing into a public
// page's document instead of linking: one initial congestion window, ten
// packets, which is what the first round trip can carry anyway.
//
// Measured with Lighthouse's simulated phone (150 ms, 1.6 Mbps), first paint of
// the same page: a 12 kB sheet goes from 0.8 s linked to 0.6 s inline, a 45 kB
// one from 1.1 s to 1.0 s. Past the window the bytes cost what the request did,
// and they are sent again with every document.
const InlineMax = 14 << 10

// StyleResolver says how one stylesheet reaches a public page. css is what to
// write into the document; "" means link it as usual. rest means css is only
// the page's first paint — app.public.css — and the named sheet still has to
// follow, without holding that paint up.
type StyleResolver func(name string) (css string, rest bool)

// WithStyles installs the resolver. The server does this for `//howl:public`
// routes only, which is the whole of the switch: a shell calls Styles once and
// never asks what kind of page it is wrapping.
func WithStyles(ctx context.Context, resolve StyleResolver) context.Context {
	return context.WithValue(ctx, stylesKey, resolve)
}

// Styles emits the document's stylesheets, from the shell:
//
//	@router.Styles("app.css")
//
// On most routes that is a <link> per sheet, by its content-hashed URL. On a
// route marked `//howl:public` a small sheet is written into the document, so
// the first paint waits for one response rather than two; see InlineMax for
// what small is, and app.public.css for a sheet that is not.
func Styles(names ...string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		resolve, _ := ctx.Value(stylesKey).(StyleResolver)
		for _, name := range names {
			href := html.EscapeString(Asset(ctx, name))
			link := `<link rel="stylesheet" href="` + href + `"/>`
			if resolve == nil {
				if _, err := io.WriteString(w, link); err != nil {
					return err
				}
				continue
			}
			css, rest := resolve(name)
			if css == "" {
				if _, err := io.WriteString(w, link); err != nil {
					return err
				}
				continue
			}
			open := "<style>"
			if nonce := templ.GetNonce(ctx); nonce != "" {
				open = `<style nonce="` + html.EscapeString(nonce) + `">`
			}
			if _, err := io.WriteString(w, open+css+"</style>"); err != nil {
				return err
			}
			if !rest {
				continue
			}
			// A sheet whose media does not match is fetched at the lowest
			// priority and blocks nothing; app.js turns it on at `load`. The
			// usual spelling does that with an inline onload, which a
			// Content-Security-Policy refuses.
			late := `<link rel="stylesheet" media="not all" data-howl-late href="` + href + `"/><noscript>` + link + `</noscript>`
			if _, err := io.WriteString(w, late); err != nil {
				return err
			}
		}
		return nil
	})
}
