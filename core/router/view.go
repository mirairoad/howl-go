package router

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"reflect"
	"strings"

	"github.com/a-h/templ"
)

// View is a page that takes its data as an argument:
//
//	type Data struct{ Clients []store.Client }
//
//	templ Head(d Data) { <title>{ d.Clients[0].Name }</title> }  // or Head()
//	templ Page(d Data) { … }
//
// Pages used to take nothing, and read what they needed from a ctx that one
// function in the application had filled for every route. A page nobody filled
// it for drew its zero values. A page that names its data cannot be drawn
// without it: the server gets it from the loader that returns that type
// (app.Load), and the browser from the same loader, as JSON.
type View struct {
	// Type is Data's, which is how the page and its loader find each other.
	Type   reflect.Type
	render func(any) templ.Component
	head   func(any) templ.Component // nil: Head takes nothing, or there is none
	decode func([]byte) (any, error)
}

// ViewOf is what fsroutes writes for a page with an argument, and for its Head
// when that takes the same one.
func ViewOf[T any](page func(T) templ.Component, head ...func(T) templ.Component) *View {
	v := &View{
		Type:   reflect.TypeFor[T](),
		render: func(d any) templ.Component { return page(d.(T)) },
		decode: func(raw []byte) (any, error) {
			var d T
			err := json.Unmarshal(raw, &d)
			return d, err
		},
	}
	if len(head) > 0 {
		v.head = func(d any) templ.Component { return head[0](d.(T)) }
	}
	return v
}

// Framed is a page's Data with something to say to the layouts above it, which
// are drawn before the page is: the name of the one client on screen, for the
// bar. It runs wherever the page is drawn, so it is a function of the data and
// nothing else.
type Framed interface {
	Frame(ctx context.Context) context.Context
}

// With is the route with its data in hand. Page, Head and Component then work
// as they do for a page that takes none; ctx is what all three are drawn with.
func (r Route) With(ctx context.Context, data any) (Route, context.Context) {
	view := r.View
	r.Page = func() templ.Component { return view.render(data) }
	if view.head != nil {
		r.Head = func() templ.Component { return view.head(data) }
	}
	if f, ok := data.(Framed); ok {
		ctx = f.Frame(ctx)
	}
	return r, ctx
}

// Local draws path in the browser, as the server's fragment for it: the head
// in an inert template, then the page in its layouts. ok is false for a route
// this build has no markup of, and the server draws that one.
//
// hydrate puts back on ctx what Config.Data put there on the server, from what
// Config.Bootstrap sent. RouteData is left in the payload it is given only for
// a page that takes no Data, whose endpoint's answer is the application's to
// decode; it is empty for every other.
func Local(routes []Route, path, payload string, hydrate func(context.Context, RenderPayload) (context.Context, error)) (out string, ok bool, err error) {
	rt, params, found := Lookup(routes, path)
	if !found || !rt.Client {
		return "", false, nil
	}
	p, err := DecodeRenderPayload(payload)
	if err != nil {
		return "", true, fmt.Errorf("payload: %w", err)
	}
	ctx := WithParams(WithCurrent(WithRoutes(context.Background(), routes), path), params)
	raw := p.RouteData
	if rt.View != nil {
		p.RouteData = nil
	}
	if ctx, err = hydrate(ctx, p); err != nil {
		return "", true, fmt.Errorf("hydrate: %w", err)
	}
	if rt.View != nil {
		data, err := rt.View.decode(raw)
		if err != nil {
			return "", true, fmt.Errorf("%s: %w", rt.View.Type, err)
		}
		rt, ctx = rt.With(ctx, data)
	}
	var sb strings.Builder
	title, head := rt.HeadParts(ctx, rt.Label)
	sb.WriteString("<template data-head><title>" + html.EscapeString(title) + "</title>" + head + "</template>")
	if err := rt.Component().Render(ctx, &sb); err != nil {
		return "", true, fmt.Errorf("render: %w", err)
	}
	return sb.String(), true, nil
}
