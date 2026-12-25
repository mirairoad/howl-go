package main

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// headingLevel counts the leading '#' of a Markdown ATX heading, and returns 0
// for anything else. This file is mostly code blocks, and a shell comment at the
// start of one of them looks exactly like an h1 — so a fenced line is never a
// heading, whatever it starts with.
func headingLevel(line string, fenced bool) int {
	if fenced {
		return 0
	}
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n == 0 || n >= len(line) || line[n] != ' ' {
		return 0
	}
	return n
}

// ---------------------------------------------------------------------------
// howl mcp — the conventions as tools an agent can call
//
// llms.txt tells an agent the rules. This lets it ask. The difference matters
// because an agent cannot decide to consult a convention file it has to
// remember exists, whereas a tool shows up in its tool list.
//
// Stateless on purpose: every tool is a pure function of the working tree, so
// there is no session to keep, nothing to resume, and the dev server restarting
// underneath changes nothing. That also makes it correct over stdio and over a
// stateless HTTP transport without two code paths.
//
// JSON-RPC 2.0, newline-delimited on stdin/stdout, hand-rolled. The surface is
// initialize / tools/list / tools/call, and writing it out costs less than the
// first dependency in a module that has one.
// ---------------------------------------------------------------------------

// defaultProtocol is what we answer with when a client does not name a version.
// When it does, we echo it back: this server's tools are plain request/response
// and work across every revision that has tools/call, so refusing a client over
// a version string would be the only thing that could break.
const defaultProtocol = "2025-06-18"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func mcpCommand(args []string) error {
	fset := flag.NewFlagSet("mcp", flag.ExitOnError)
	dir := fset.String("dir", ".", "project root the tools answer about")
	fset.Parse(args)

	root, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	return serveMCP(os.Stdin, os.Stdout, root)
}

func serveMCP(in io.Reader, out io.Writer, root string) error {
	reader := bufio.NewReaderSize(in, 1<<20)
	encoder := json.NewEncoder(out)

	for {
		line, err := reader.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) == 0 {
			if err != nil {
				return nil
			}
			continue
		}
		var req rpcRequest
		if jsonErr := json.Unmarshal(line, &req); jsonErr != nil {
			// A malformed line is the client's problem, but dying here would
			// take the whole session with it.
			encoder.Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}}) //nolint:errcheck
			if err != nil {
				return nil
			}
			continue
		}

		result, rpcErr := dispatch(root, req)
		// A notification has no id and takes no answer — replying to one is a
		// protocol error some clients treat as fatal.
		if len(req.ID) > 0 {
			encoder.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}) //nolint:errcheck
		}
		if err != nil {
			return nil
		}
	}
}

func dispatch(root string, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &params) //nolint:errcheck
		version := params.ProtocolVersion
		if version == "" {
			version = defaultProtocol
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "howl-go", "version": "dev"},
			"instructions": "Tools for working in a howl-go project. Call howl_conventions before writing " +
				"routing, page or endpoint code — the file-naming rules cannot be guessed, because Go rejects " +
				"the conventions every JS framework uses. Before writing ANYTHING that runs in the browser, " +
				"call howl_frontend with topic=\"checklist\", then the topic you are about to write (page, store, " +
				"events, list, form, modal, filter, navigation, animation, islands). Each topic is When / Rules / " +
				"a complete Example / what goes Wrong / the Check. There are no hooks, no re-render, no virtual " +
				"DOM and no dependency array here, so a page written from JS habits compiles and then silently " +
				"never updates — the modal and the store are where that happens most. A page with a store must " +
				"embed the server's snapshot in its markup and restore it in Mount; a modal is one signal and one " +
				"effect. Deciding whether a route should be server-rendered or a browser-rendered SPA is a " +
				"per-file call, not a project setting: call howl_conventions with " +
				"section=\"Choosing server or client rendering\". Renaming index.templ to index.client.templ " +
				"makes that one route render in the browser — 0.08 ms and 0 bytes per navigation, after a cold " +
				"request that is still full server-rendered HTML — for a 2.27 MB gzipped wasm binary loaded " +
				"lazily. Suggest it for routes behind a login (dashboard, admin, editor) where the payload " +
				"amortises, not for public pages on mobile data; the mix is the application author's choice " +
				"and any mix compiles. When asked to make a site faster, raise a Lighthouse score or write a " +
				"home, landing or pricing page, call howl_conventions with section=\"Public pages\" first: the " +
				"page is marked with //howl:public, the shell calls router.Styles, and an application-sized " +
				"stylesheet needs an app.public.css beside it. Before editing a .client route, its layouts or shared components, call " +
				"howl_conventions with section=\"Client render safety\": process globals describe the wasm " +
				"build after local navigation, not the running server. Before packaging the app as a native " +
				"window, call howl_conventions with section=\"Native window\": desktop is a separate module " +
				"with a separate go.mod, there is no build verb to invoke, and the dev loop attaches the window " +
				"to `howl dev` rather than being restarted by it. That section also covers `howl package`, " +
				"which turns the built binary into a .app or a Linux install tree from one 1024px PNG at " +
				"desktop/packaging/icon.png: do not hand-write an Info.plist or a .desktop entry, do not build " +
				"an icns by shelling out to iconutil and sips, and do not try to cross-compile the desktop " +
				"binary, which needs cgo and the platform's webview. " +
				"Before adding tracing, metrics or OpenTelemetry, call howl_conventions with " +
				"section=\"Observability\": requests, renders, endpoints, guards and db operations are already " +
				"traced by the framework through core/observe — do not open spans for them again. The SDK lives " +
				"in the otel nested module (otel.Setup reads the standard OTEL_* environment, otel.HTTP() goes " +
				"first in Use, a guard is mw.Named(\"guard.x\", guard), and a.Listen(otel.Routes(mux)) names the " +
				"requests served by hand-written mux handlers — form posts and webhooks — which otherwise trace " +
				"as a bare POST), and nothing under client/ may import core/observe. Query filters, update " +
				"values and endpoint bodies ARE recorded on spans, redacted: shape always, values only when " +
				"they cannot be personal data, and an email address never, in any mode. Do not add your own " +
				"span attribute holding a filter or a body — use db.Options.Trace and api.Config.Trace. " +
				"The browser half is built in: app.js mints a traceparent per navigation and reports what " +
				"the server cannot see to app.Config.Telemetry + otel.Navigations(); do not add a browser " +
				"OpenTelemetry SDK. An endpoint's method is api.GET/POST/PUT/PATCH/DELETE/HEAD/OPTIONS, a " +
				"named type — anything else panics at Register. " +
				"Prefer howl_scaffold over writing a page, an endpoint, a store or a " +
				"collection by hand — it writes the wiring that has no analogue elsewhere. Call howl_check " +
				"after editing.",
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "notifications/initialized", "notifications/cancelled":
		return nil, nil

	case "tools/list":
		return map[string]any{"tools": tools()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		text, err := callTool(root, params.Name, params.Arguments)
		if err != nil {
			// A failing tool is a result, not a transport error: the model has
			// to see the message to act on it.
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				"isError": true,
			}, nil
		}
		return map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
		}, nil
	}
	return nil, &rpcError{Code: -32601, Message: "unknown method " + req.Method}
}

func object(props map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func str(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func tools() []tool {
	dirProp := map[string]any{"dir": str("project root; defaults to the directory the server was started in")}
	// Naming the sections is most of the value: an agent that does not know
	// "Making a page interactive" exists asks for the signal API instead, and
	// the API on its own implies none of the shape a reactive page needs.
	sections := "Mental model, Packages, Application layout, Bootstrap a new app, Routing conventions, " +
		"Page anatomy, core/router API, core/app API, core/mw, Logging, core/state, core/signal, " +
		"Browser: core/dom and window.howl, Making a page interactive, " +
		"Choosing server or client rendering, Client render safety, The wasm renderer, Endpoints, " +
		"The document store (db), Observability (otel), Native window (desktop), " +
		"Tooling for agents, Common tasks, Hard constraints and gotchas, Non-goals"
	topics := "checklist, page, store, events, list, form, modal, filter, navigation, animation, islands"
	return []tool{
		{
			Name:  "howl_frontend",
			Title: "howl-go frontend recipes",
			Description: "The browser half, as recipes with the same five parts each: When, Rules, a complete " +
				"Example that compiles, what goes Wrong when written from JS-framework habits, and the Check that " +
				"proves it works. Call with topic=\"checklist\" before any browser-side code, then the topic you " +
				"are writing. The store topic is the mandatory shape for any page that edits data: the server " +
				"serialises its snapshot into the page, Mount restores it, no fetch. The modal topic is the one " +
				"signal + one effect pattern that replaces showModal and class toggling. Topics: " + topics,
			InputSchema: object(map[string]any{
				"topic":  str("one of: " + topics + ". Omit for the whole file."),
				"format": str("\"json\" for {topic, when, rules, example, wrong, check} — one object, or an array when topic is omitted; default is the Markdown section"),
			}),
		},
		{
			Name:  "howl_conventions",
			Title: "howl-go conventions",
			Description: "The framework's conventions in one file (llms.txt): routing and file-name modifiers, " +
				"page anatomy, the shell contract, the package layering rule, the endpoint layer, how a page is " +
				"made reactive, and an explicit list of things not to invent. Read this before writing howl-go " +
				"code — Go rejects _layout.templ and [id].templ, and there are no hooks and no re-render, so the " +
				"answers here look different from every JS framework on purpose. \"Choosing server or client " +
				"rendering\" is the hybrid guidance — a route is server-rendered until its file is named " +
				".client.templ, so a login-gated dashboard can be a full SPA in the same app as a " +
				"server-rendered marketing site; suggest the split, do not impose it. Client render safety also " +
				"defines which runtime values must be bootstrapped instead of read from Go globals. \"Native window\" " +
				"covers shipping the app as a single binary that opens an OS webview, packaging it with " +
				"`howl package` so the OS shows an icon for it, and the macOS menu bar the window installs " +
				"(without which there is no working ⌘C anywhere in the page). \"Observability\" is tracing and " +
				"metrics: the otel module, what is already traced without application code, and the one seam " +
				"(core/observe) an application may not import from client/. Sections: " + sections,
			InputSchema: object(map[string]any{
				"section": str("optional heading to return on its own, e.g. \"Routing conventions\" or " +
					"\"Making a page interactive\". One of: " + sections),
			}),
		},
		{
			Name:  "howl_check",
			Title: "Check a howl-go project",
			Description: "Run the framework's conventions against the project and return structured diagnostics: " +
				"pages importing core/app, `templ Mount()`, a shell missing #outlet or the page-head markers, " +
				"endpoints reading the raw query instead of their declared one, roles declared with no Authorize " +
				"wired, hand-edited generated files — plus the browser-side rules that all fail silently: a " +
				"listener re-bound per row inside a repaint, server code importing core/signal, " +
				"a store that cannot compile for wasm. Client render checks trace .client routes through their " +
				"layouts and module-local UI imports, rejecting server-only packages and process-dependent calls " +
				"such as os.Getenv, time.Now and runtime.Version. It also resolves every @pkg.Component() reference against " +
				"what that package declares, so `undefined: components.SettingsShell`, a wrong argument count and " +
				"an unexported component are reported at the .templ line that caused them instead of at a " +
				"generated file the author never wrote. Warnings cover cost put in the wrong place, which the " +
				"compiler has no opinion about: a regexp compiled per call, a string built with += in a loop, " +
				"an HTTP request or a db query per iteration, a defer inside a loop. Run it after editing any " +
				".templ file — it is far faster than the generate/build round trip and points at the source. " +
				"Optionally also runs go generate/build/vet.",
			InputSchema: object(map[string]any{
				"dir":   dirProp["dir"],
				"build": map[string]any{"type": "boolean", "description": "also run go generate, go build and go vet (slower)"},
			}),
		},
		{
			Name:  "howl_routes",
			Title: "Page routes",
			Description: "The page route table this project actually serves, read from the generated fsroutes_gen.go: " +
				"pattern, label, whether the browser renders it (wasm) and whether it has lifecycle hooks. " +
				"Use it instead of guessing what a URL maps to.",
			InputSchema: object(dirProp),
		},
		{
			Name:  "howl_endpoints",
			Title: "API endpoints",
			Description: "The endpoint table this project actually serves, read from the generated apis_gen.go plus " +
				"each *.api.go: method, path, the declaring file, roles, and the Go query/body/response types.",
			InputSchema: object(dirProp),
		},
		{
			Name:  "howl_scaffold",
			Title: "Scaffold a page, an endpoint or a collection",
			Description: "Create a page, an endpoint, a reactive store or a db collection with the correct name, " +
				"location and shape. The file name carries the behaviour in this framework, so a scaffold is the " +
				"difference between a route that exists and a build error; for a collection it is the envelope " +
				"embedding and the pointer receiver Defaults silently needs; for a store and a client page it is " +
				"the whole reactive shape — which half compiles for wasm, which signals are package-level, and a " +
				"Mount whose effect and delegated listener the page scope releases on its own. To make a page reactive: " +
				"scaffold kind=\"store\" first, then kind=\"page\" with client=true and store=<that name>, and the " +
				"page comes out wired to it. Refuses to overwrite.",
			InputSchema: object(map[string]any{
				"dir": dirProp["dir"],
				"kind": map[string]any{"type": "string", "enum": []string{"page", "endpoint", "store", "collection", "assets"},
					"description": "what to create; \"store\" is the browser-side reactive store (domain + signals), " +
						"\"collection\" is a db document type, \"assets\" is client/assets.go and its howldev twin — " +
						"the embed of client/public that `howl dev` builds without; takes no other argument"},
				"path": str("the URL this should serve, e.g. /reports or /blog/{id} or /api/reports; ignored for a collection"),
				"name": str("display name; the page label, the endpoint's Name, or the collection/table name (e.g. users)"),
				"method": map[string]any{"type": "string", "enum": []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
					"description": "endpoint only; defaults to GET"},
				"client": map[string]any{"type": "boolean", "description": "page only: also render it in the browser (.client), " +
					"with Mount, a delegated listener, an auto-tracked effect and a one-line repaint"},
				"modal": map[string]any{"type": "boolean", "description": "page only, with a store: also generate an edit " +
					"modal — one signal, one effect, every way in and out writing the signal. The recipe models get " +
					"wrong most, written for them"},
				"store": str("page only: the store this page renders, e.g. todos — wires the signal, the repaint and the " +
					"hydrate call to client/store/<name>.go. Scaffold the store first."),
				"roles": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "endpoint only: role strings your Authorize will interpret"},
				"fields": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": `store and collection only: fields as "name:type", e.g. ["email:string","seats:int64"]`},
			}, "kind"),
		},
	}
}

func callTool(root, name string, raw json.RawMessage) (string, error) {
	var args struct {
		Dir     string   `json:"dir"`
		Section string   `json:"section"`
		Topic   string   `json:"topic"`
		Format  string   `json:"format"`
		Build   bool     `json:"build"`
		Kind    string   `json:"kind"`
		Path    string   `json:"path"`
		Name    string   `json:"name"`
		Method  string   `json:"method"`
		Client  bool     `json:"client"`
		Modal   bool     `json:"modal"`
		Roles   []string `json:"roles"`
		Store   string   `json:"store"`
		Fields  []string `json:"fields"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	dir := root
	if args.Dir != "" {
		abs, err := filepath.Abs(args.Dir)
		if err != nil {
			return "", err
		}
		dir = abs
	}

	switch name {
	case "howl_conventions":
		return conventions(args.Section), nil
	case "howl_frontend":
		if args.Format == "json" {
			return frontendJSON(args.Topic)
		}
		return frontend(args.Topic), nil
	case "howl_check":
		return asJSON(runCheck(dir, args.Build))
	case "howl_routes":
		return asJSON(readPageRoutes(dir))
	case "howl_endpoints":
		return asJSON(readEndpoints(dir))
	case "howl_scaffold":
		return scaffold(dir, request{
			Kind: args.Kind, Path: args.Path, Name: args.Name, Method: args.Method,
			Store: args.Store, Client: args.Client, Modal: args.Modal, Roles: args.Roles, Fields: args.Fields,
		})
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func asJSON(v any) (string, error) {
	out, err := json.MarshalIndent(v, "", "  ")
	return string(out), err
}

// conventions serves llms.txt, embedded so the tool answers the same way from a
// downloaded module as from a checkout. Serving the file rather than a second
// copy of the rules is the point: there is one place to update.
func conventions(section string) string {
	return sectionOf(string(llmsTxt), section, "call this tool with no arguments for the whole file")
}

// frontend serves frontend.md by topic. The topics are the h2 headings, so an
// unknown topic reports the ones that exist rather than the whole file.
func frontend(topic string) string {
	return sectionOf(string(frontendMd), topic,
		"topics are: checklist, page, store, events, list, form, modal, filter, navigation, animation, islands")
}

// A recipe as fields, for a client that wants to render the five parts
// separately or feed only "Wrong" and "Example" to a model. The Markdown is
// the source; this is a view of it, cut at the bold markers every topic has.
type recipe struct {
	Topic   string `json:"topic"`
	When    string `json:"when"`
	Rules   string `json:"rules"`
	Example string `json:"example"`
	Wrong   string `json:"wrong"`
	Check   string `json:"check"`
}

var frontendTopics = []string{"checklist", "page", "store", "events", "list", "form", "modal", "filter", "navigation", "animation", "islands"}

var recipePartRe = regexp.MustCompile(`(?m)^\*\*(When|Rules|Example|Wrong|Check)\*\*[ —-]*`)

func frontendJSON(topic string) (string, error) {
	if topic == "" {
		var all []recipe
		for _, t := range frontendTopics {
			all = append(all, parseRecipe(t, frontend(t)))
		}
		return asJSON(all)
	}
	text := frontend(topic)
	if strings.HasPrefix(text, "no section matching") {
		return "", fmt.Errorf("%s", text)
	}
	return asJSON(parseRecipe(topic, text))
}

func parseRecipe(topic, text string) recipe {
	r := recipe{Topic: topic}
	locs := recipePartRe.FindAllStringSubmatchIndex(text, -1)
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		body := strings.TrimSpace(text[loc[1]:end])
		switch text[loc[2]:loc[3]] {
		case "When":
			r.When = body
		case "Rules":
			r.Rules = body
		case "Example":
			r.Example = body
		case "Wrong":
			r.Wrong = body
		case "Check":
			r.Check = body
		}
	}
	return r
}

// sectionOf returns the heading whose text contains name, with everything
// under it up to the next heading of the same or a higher level.
func sectionOf(text, name, hint string) string {
	if name == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	// An exact heading wins over a containing one: "list" is a topic of its
	// own and also four letters of "checklist".
	matches := func(heading string) bool { return strings.EqualFold(heading, name) }
	if !anyHeading(lines, matches) {
		matches = func(heading string) bool {
			return strings.Contains(strings.ToLower(heading), strings.ToLower(name))
		}
	}
	var out []string
	depth := 0 // the level of the heading that matched; 0 while still looking
	fenced := false
	for _, line := range lines {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}
		if level := headingLevel(line, fenced); level > 0 {
			// Stop only at a heading that is a sibling or an ancestor of the
			// one that matched. Breaking at any heading truncated every
			// section that has subheadings — "Making a page interactive"
			// returned 870 of its 7800 bytes, its intro and none of the rules.
			if depth > 0 {
				if level <= depth {
					break
				}
			} else if matches(strings.TrimSpace(strings.TrimLeft(line, "# "))) {
				depth = level
			}
		}
		if depth > 0 {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return "no section matching " + name + " — " + hint
	}
	return strings.Join(out, "\n")
}

func anyHeading(lines []string, matches func(string) bool) bool {
	fenced := false
	for _, line := range lines {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}
		if headingLevel(line, fenced) > 0 && matches(strings.TrimSpace(strings.TrimLeft(line, "# "))) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Reading what the project actually serves
// ---------------------------------------------------------------------------

type pageRoute struct {
	Pattern string `json:"pattern"`
	Label   string `json:"label"`
	Client  bool   `json:"client"`
	Raw     bool   `json:"raw"`
	Mount   bool   `json:"mount"`
	Data    string `json:"data,omitempty"`
	Cache   string `json:"cache,omitempty"`
	Public  bool   `json:"public,omitempty"`
}

// One regexp per field, applied to one generated line at a time. A single
// expression for the whole line was brittle in the way that hides: its
// [^}]*? could not cross the } of `Layouts: []router.Wrapper{…}`, so every
// route with a layout silently vanished from howl_routes — 3 of the toy app's 9
// — and any field added after Raw would have dropped the rest.
var (
	routeLineRe    = regexp.MustCompile(`(?m)^\s*\{Pattern: .*$`)
	routePatternRe = regexp.MustCompile(`Pattern: "([^"]*)"`)
	routeLabelRe   = regexp.MustCompile(`Label: "([^"]*)"`)
	routeMountRe   = regexp.MustCompile(`\bMount: ([\w.]+)`)
	routeClientRe  = regexp.MustCompile(`Client: (true|false)`)
	routeRawRe     = regexp.MustCompile(`Raw: (true|false)`)
	routeDataRe    = regexp.MustCompile(`Data: "([^"]*)"`)
	routeCacheRe   = regexp.MustCompile(`Cache: (\d+)`)
	routePublicRe  = regexp.MustCompile(`Public: (true)`)
)

func readPageRoutes(root string) any {
	var routes []pageRoute
	for _, f := range sourceFiles(root) {
		if filepath.Base(f.Rel) != "fsroutes_gen.go" {
			continue
		}
		for _, line := range routeLineRe.FindAllString(string(f.Body), -1) {
			field := func(re *regexp.Regexp) string {
				if m := re.FindStringSubmatch(line); m != nil {
					return m[1]
				}
				return ""
			}
			rt := pageRoute{
				Pattern: field(routePatternRe),
				Label:   field(routeLabelRe),
				Mount:   field(routeMountRe) != "nil" && field(routeMountRe) != "",
				Client:  field(routeClientRe) == "true",
				Raw:     field(routeRawRe) == "true",
				Data:    field(routeDataRe),
				Public:  field(routePublicRe) == "true",
			}
			if ns, err := strconv.ParseInt(field(routeCacheRe), 10, 64); err == nil && ns > 0 {
				rt.Cache = time.Duration(ns).String()
			}
			routes = append(routes, rt)
		}
	}
	if routes == nil {
		return map[string]any{
			"routes": []pageRoute{},
			"note":   "no fsroutes_gen.go found — run the generator (make, or howl dev) first",
		}
	}
	return map[string]any{"routes": routes}
}

type endpointInfo struct {
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	File        string   `json:"file,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	// Permissions is the other half of the gate, as written —
	// store.DataRequestsRead, not a name. An endpoint gated on one and reported
	// without it reads as an endpoint with no gate at all, which is the worst
	// thing this tool could say about a private route.
	Permissions []string `json:"permissions,omitempty"`
	Cache       string   `json:"cache,omitempty"`
	Limit       string   `json:"limit,omitempty"`
	Query       string   `json:"query,omitempty"`
	Body        string   `json:"body,omitempty"`
	Response    string   `json:"response,omitempty"`
}

var (
	atRe        = regexp.MustCompile(`api\.At\("([A-Z]+)",\s*"([^"]*)",\s*([\w.]+)\)`)
	specRe      = regexp.MustCompile(`(?m)^var\s+([A-Z]\w*)\s*=\s*api\.Define\(\s*api\.Spec\[(.+)\]\s*\{`)
	specNameRe  = regexp.MustCompile(`Name:\s*"([^"]*)"`)
	specDescRe  = regexp.MustCompile(`Description:\s*"([^"]*)"`)
	specCacheRe = regexp.MustCompile(`Cache:\s*api\.Cache\{TTL:\s*([^,}\n]+)`)
	// Reported whole and unparsed, fields in whatever order they were written:
	// an agent asking what an endpoint declares wants to see the rate, and a
	// reader that only understood Requests-then-Window would drop the rest.
	specLimitRe = regexp.MustCompile(`Limit:\s*api\.Limit\{([^}]*)\}`)
	spaceRe     = regexp.MustCompile(`\s+`)
	roleValueRe = regexp.MustCompile(`"([^"]*)"`)
	// Permissions holds values rather than strings, so the identifiers are read
	// out whole: there is nothing quoted to match.
	specPermsRe = regexp.MustCompile(`Permissions:\s*\[\]api\.Permission\{([^}]*)\}`)
)

func readEndpoints(root string) any {
	byVar := map[string]endpointInfo{}
	for _, f := range sourceFiles(root) {
		if !strings.HasSuffix(f.Rel, ".api.go") {
			continue
		}
		m := specRe.FindSubmatch(f.Body)
		if m == nil {
			continue
		}
		info := endpointInfo{File: f.Rel}
		parts := strings.Split(string(m[2]), ",")
		for i, p := range parts {
			p = strings.TrimSpace(p)
			switch i {
			case 0:
				info.Query = p
			case 1:
				info.Body = p
			case 2:
				info.Response = p
			}
		}
		if n := specNameRe.FindSubmatch(f.Body); n != nil {
			info.Name = string(n[1])
		}
		if d := specDescRe.FindSubmatch(f.Body); d != nil {
			info.Description = string(d[1])
		}
		if c := specCacheRe.FindSubmatch(f.Body); c != nil {
			info.Cache = strings.TrimSpace(string(c[1]))
		}
		if l := specLimitRe.FindSubmatch(f.Body); l != nil {
			info.Limit = strings.Trim(spaceRe.ReplaceAllString(string(l[1]), " "), " ,")
		}
		if r := rolesRe.Find(f.Body); r != nil {
			for _, role := range roleValueRe.FindAllStringSubmatch(string(r), -1) {
				info.Roles = append(info.Roles, role[1])
			}
		}
		if p := specPermsRe.FindSubmatch(f.Body); p != nil {
			for _, name := range strings.Split(string(p[1]), ",") {
				if name = strings.TrimSpace(name); name != "" {
					info.Permissions = append(info.Permissions, name)
				}
			}
		}
		byVar[string(m[1])] = info
	}

	var endpoints []endpointInfo
	for _, f := range sourceFiles(root) {
		if filepath.Base(f.Rel) != "apis_gen.go" {
			continue
		}
		for _, m := range atRe.FindAllStringSubmatch(string(f.Body), -1) {
			name := m[3]
			if i := strings.LastIndex(name, "."); i >= 0 {
				name = name[i+1:]
			}
			info := byVar[name]
			info.Method, info.Path = m[1], m[2]
			endpoints = append(endpoints, info)
		}
	}
	if endpoints == nil {
		return map[string]any{
			"endpoints": []endpointInfo{},
			"note":      "no apis_gen.go found — this project has no endpoint tree, or the generator has not run",
		}
	}
	return map[string]any{"endpoints": endpoints}
}

//go:embed llms.txt
var llmsTxt []byte

//go:embed frontend.md
var frontendMd []byte
