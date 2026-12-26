// Package render is the browser renderer with the build tag taken off.
//
// wasm/main.go is `//go:build js && wasm`, so nothing in it can run under
// `go test` on the host — and it holds the one decision that matters for a
// .client route: how the render context is rebuilt from the payload app.js
// hands over. The failure that leaves is silent. A route whose data was never
// installed here renders correctly on the cold request, because the server's
// Config.Data filled its context, and renders empty on the second visit,
// because the store's accessors return the zero value on a miss. No build
// breaks, nothing logs. Everything that does not need syscall/js lives in this
// package so render_test.go can hold it against the server's render of the
// same route.
package render

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mirairoad/howl-go/core/router"
	"github.com/mirairoad/howl-go/core/state"
	"github.com/mirairoad/howl-go/examples/toy_app/client/store"
)

// Page renders the route at path — the page plus its layouts, behind the same
// <template data-head> prefix the server sends — from the payload the browser
// has for it. ok is false for a route the wasm build does not render; the
// client then asks the server, which answers or 404s.
func Page(routes []router.Route, path, payload string) (html string, ok bool, err error) {
	return router.Local(routes, path, payload, Context)
}

// Context is the browser's counterpart of Config.Data: everything a component
// may read from ctx besides the route and its own Data, rebuilt from the
// payload. Bootstrap is decoded as the type the server's Bootstrap hook
// returned. RouteData is there only for a page that takes no Data, and is
// decoded as the type this application's client routes render from. A page
// that reads anything else from ctx is a page that will render its zero value
// here.
func Context(ctx context.Context, p router.RenderPayload) (context.Context, error) {
	ctx, err := state.Hydrate[store.Meta](ctx, p.Bootstrap)
	if err != nil || len(p.RouteData) == 0 {
		return ctx, err
	}
	var m store.Metrics
	if err := json.Unmarshal(p.RouteData, &m); err != nil {
		return nil, fmt.Errorf("route data: %w", err)
	}
	return store.WithMetrics(ctx, m), nil
}
