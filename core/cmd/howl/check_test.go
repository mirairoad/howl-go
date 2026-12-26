package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// project writes a throwaway module from a map of relative paths to contents.
func project(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const goodShell = `package pages

templ App(title, head string) {
	<html>
		<head>
			<title>{ title }</title>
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

func rules(result checkResult) map[string]Diagnostic {
	out := map[string]Diagnostic{}
	for _, d := range result.Diagnostics {
		out[d.Rule] = d
	}
	return out
}

func TestCleanProjectPasses(t *testing.T) {
	root := project(t, map[string]string{"client/pages/app.templ": goodShell})
	result := runCheck(root, false)
	if !result.OK || result.Warnings != 0 {
		t.Fatalf("clean project reported %#v", result.Diagnostics)
	}
}

// The layering rule the whole page tree depends on. Breaking it produces either
// an import cycle or net/http linked into the wasm build — neither of which
// says "a page imported core/app".
func TestPageImportingAppIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/index.templ": `package pages

import "github.com/mirairoad/howl-go/core/app"

templ Page() { <p>{ app.Canonical("/") }</p> }
`,
	})
	found := rules(runCheck(root, false))
	d, ok := found["page-imports-app"]
	if !ok || d.Level != "error" {
		t.Fatalf("diagnostics = %#v", found)
	}
	if d.Line != 3 {
		t.Fatalf("line = %d, want 3", d.Line)
	}
}

func TestTemplMountIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ":   goodShell,
		"client/pages/index.templ": "package pages\n\ntempl Mount() {\n\t<p>no</p>\n}\n",
	})
	if _, ok := rules(runCheck(root, false))["templ-mount"]; !ok {
		t.Fatal("`templ Mount()` was accepted; it cannot compile to anything useful")
	}
}

func TestShellContractIsChecked(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": `package pages

templ App(title, head string) {
	<html><body><main>{ children... }</main></body></html>
}
`,
	})
	found := rules(runCheck(root, false))
	for _, rule := range []string{"shell-outlet", "shell-data-route", "shell-page-head", "shell-client-config"} {
		if _, ok := found[rule]; !ok {
			t.Errorf("%s not reported for a shell missing everything", rule)
		}
	}
}

// A shell that only mentions howl-client in prose is not publishing it. This
// was a real false negative: examples/hello passed while shipping the older
// config, because the comment explaining the migration contained the string.
func TestProseInACommentIsNotConfiguration(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": `package pages

templ App(title, head string) {
	<html>
		<head>
			<!-- on main this is @templ.JSONScript("howl-client", router.ClientConfig(ctx)) -->
			@templ.JSONScript("howl-wasm-routes", router.NeedsWasm(router.Routes(ctx)))
			<!--page-head-->
			@templ.Raw(head)
			<!--/page-head-->
		</head>
		<body><main id="outlet" data-route={ router.Current(ctx) }>{ children... }</main></body>
	</html>
}
`,
	})
	d, ok := rules(runCheck(root, false))["shell-client-config"]
	if !ok {
		t.Fatal("a shell publishing the older config passed because a comment mentioned the new one")
	}
	if d.Level != "warning" {
		t.Fatalf("level = %s — the older form still works, so this is a migration warning", d.Level)
	}
}

// Declaring roles with nothing wired to interpret them lets every caller
// through. The framework panics at registration; this catches it before the
// program runs at all.
func TestRolesWithoutAuthorize(t *testing.T) {
	endpoint := `package apis

import "github.com/mirairoad/howl-go/core/api"

var Purge = api.Define(api.Spec[api.None, api.None, api.None]{
	Name:  "Purge",
	Roles: []string{"admin"},
	Handler: func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`
	root := project(t, map[string]string{"server/apis/purge.post.api.go": endpoint})
	if _, ok := rules(runCheck(root, false))["roles-unwired"]; !ok {
		t.Fatal("roles with no Authorize anywhere in the module was accepted")
	}

	wired := project(t, map[string]string{
		"server/apis/purge.post.api.go": endpoint,
		"main.go": `package main

func main() {
	api.Register(mux, api.Config{Authorize: bearer(token)}, apis.FsApiRoutes()...)
}
`,
	})
	if _, ok := rules(runCheck(wired, false))["roles-unwired"]; ok {
		t.Fatal("roles reported as unwired even though Authorize is configured")
	}
}

// The same mistake on the other vertical. api.Register panics for this at
// startup rather than serving it, which is the right failure — and a panic on
// deploy is still a worse place to find out than a check before the commit.
func TestPermissionsWithoutPermit(t *testing.T) {
	endpoint := `package apis

import "github.com/mirairoad/howl-go/core/api"

var Purge = api.Define(api.Spec[api.None, api.None, api.None]{
	Name:        "Purge",
	Permissions: []api.Permission{store.SettingsPurge},
	Handler:     func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`
	root := project(t, map[string]string{"server/apis/purge.post.api.go": endpoint})
	if _, ok := rules(runCheck(root, false))["permissions-unwired"]; !ok {
		t.Fatal("permissions with no Permit anywhere in the module was accepted")
	}
	// And not reported as the other rule: an endpoint gated on permissions and
	// naming no roles needs no Authorize, and saying it does would send somebody
	// to wire the wrong half.
	if _, ok := rules(runCheck(root, false))["roles-unwired"]; ok {
		t.Fatal("an endpoint declaring only Permissions was reported as roles-unwired")
	}

	wired := project(t, map[string]string{
		"server/apis/purge.post.api.go": endpoint,
		"main.go": `package main

func main() {
	api.Register(mux, api.Config{Permit: grants(store)}, apis.FsApiRoutes()...)
}
`,
	})
	if _, ok := rules(runCheck(wired, false))["permissions-unwired"]; ok {
		t.Fatal("permissions reported as unwired even though Permit is configured")
	}
}

// An empty literal is not a gate, and reporting it as one would send somebody
// to wire a Permit that nothing asks for.
func TestEmptyPermissionsIsNotAGate(t *testing.T) {
	root := project(t, map[string]string{"server/apis/open.api.go": `package apis

import "github.com/mirairoad/howl-go/core/api"

var Open = api.Define(api.Spec[api.None, api.None, api.None]{
	Name:        "Open",
	Permissions: []api.Permission{},
	Handler:     func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`})
	if _, ok := rules(runCheck(root, false))["permissions-unwired"]; ok {
		t.Fatal("an empty Permissions literal was read as a gate")
	}
}

// Declaring a typed query and then reading the raw one is legal Go that defeats
// the entire layer, so it is a warning rather than a silent difference in
// behaviour between what the endpoint documents and what it does.
func TestRawQueryInAnEndpoint(t *testing.T) {
	root := project(t, map[string]string{
		"server/apis/events.api.go": `package apis

var List = api.Define(api.Spec[Filter, api.None, []Event]{
	Name: "Events",
	Handler: func(r *api.Request[Filter, api.None]) ([]Event, error) {
		signal := r.HTTP.URL.Query().Get("signal")
		return find(signal)
	},
})
`,
	})
	if _, ok := rules(runCheck(root, false))["typed-query"]; !ok {
		t.Fatal("an endpoint bypassing its own declared query went unreported")
	}
}

func TestTwoEndpointsInOneFile(t *testing.T) {
	root := project(t, map[string]string{
		"server/apis/pair.api.go": `package apis

var One = api.Define(api.Spec[api.None, api.None, api.None]{Name: "One"})
var Two = api.Define(api.Spec[api.None, api.None, api.None]{Name: "Two"})
`,
	})
	if _, ok := rules(runCheck(root, false))["one-endpoint-per-file"]; !ok {
		t.Fatal("two endpoints in one file were accepted; the file name can only describe one URL")
	}
}

func TestJobFiles(t *testing.T) {
	const job = `package tasks

// var Old = jobs.Define(jobs.Spec[jobs.None]{Name: "a.b"}) — an example in a comment is not a job.
var %s = jobs.Define(jobs.Spec[jobs.None]{
	Name: "%s",
})
`
	clean := project(t, map[string]string{
		"server/jobs/tasks/one.job.go": fmt.Sprintf(job, "One", "one"),
		"server/jobs/tasks/two.job.go": fmt.Sprintf(job, "Two", "two"),
	})
	for _, d := range runCheck(clean, false).Diagnostics {
		if strings.Contains(d.Rule, "job") {
			t.Fatalf("a well-formed job tree was reported: %+v", d)
		}
	}

	bad := project(t, map[string]string{
		"server/jobs/tasks/pair.job.go":        fmt.Sprintf(job, "One", "one") + "\nvar Two = jobs.Define(jobs.Spec[jobs.None]{})\n",
		"server/jobs/tasks/digest.cron.job.go": fmt.Sprintf(job, "Digest", "digest"),
		"server/jobs/a/first.job.go":           fmt.Sprintf(job, "First", "same.event"),
		"server/jobs/b/second.job.go":          fmt.Sprintf(job, "Second", "same.event"),
	})
	got := rules(runCheck(bad, false))
	for _, rule := range []string{"one-job-per-file", "job-file-modifier", "duplicate-job-event"} {
		if _, ok := got[rule]; !ok {
			t.Errorf("%s went unreported", rule)
		}
	}
}

// A field with a query tag is an input, not a wire shape. Flagging it taught
// the rule to cry wolf on every endpoint that takes a filter.
func TestQueryTagsAreNotMissingJSONTags(t *testing.T) {
	root := project(t, map[string]string{
		"server/apis/series.api.go": "package apis\n\ntype Query struct {\n\tName  string `query:\"name\"`\n\tLimit int    `query:\"limit\"`\n}\n",
	})
	for _, d := range runCheck(root, false).Diagnostics {
		if d.Rule == "json-tag" {
			t.Fatalf("query fields reported as missing json tags: %#v", d)
		}
	}
}

func TestGeneratedFileWithoutItsHeader(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/fsroutes_gen.go": "package pages\n\nfunc FsClientRoutes() []router.Route { return nil }\n",
	})
	if _, ok := rules(runCheck(root, false))["edited-generated"]; !ok {
		t.Fatal("a generated file that lost its header went unreported")
	}
}

// ---------------------------------------------------------------------------
// The MCP server
// ---------------------------------------------------------------------------

func exchange(t *testing.T, root string, requests ...string) []map[string]any {
	t.Helper()
	in := strings.NewReader(strings.Join(requests, "\n") + "\n")
	var out bytes.Buffer
	if err := serveMCP(in, &out, root); err != nil {
		t.Fatal(err)
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("response is not JSON: %q", line)
		}
		responses = append(responses, v)
	}
	return responses
}

func TestMCPHandshake(t *testing.T) {
	root := project(t, map[string]string{"client/pages/app.templ": goodShell})
	responses := exchange(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	)

	// Two requests, one notification: a notification must not be answered, and
	// some clients treat a reply to one as fatal.
	if len(responses) != 2 {
		t.Fatalf("got %d responses for 2 requests and 1 notification", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocolVersion = %v — the client's version should be echoed", result["protocolVersion"])
	}
	if _, ok := result["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatal("tools capability not advertised")
	}

	tools := responses[1]["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"howl_conventions", "howl_check", "howl_routes", "howl_endpoints", "howl_scaffold"} {
		if !names[want] {
			t.Errorf("tool %s missing from tools/list", want)
		}
	}
}

func TestMCPCheckToolReturnsDiagnostics(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ":   goodShell,
		"client/pages/index.templ": "package pages\n\ntempl Mount() {\n\t<p>no</p>\n}\n",
	})
	responses := exchange(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"howl_check","arguments":{"build":false}}}`,
	)
	content := responses[0]["result"].(map[string]any)["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "templ-mount") {
		t.Fatalf("check tool did not report the rule: %s", text)
	}
}

func TestMCPConventionsServesTheFile(t *testing.T) {
	responses := exchange(t, t.TempDir(),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"howl_conventions","arguments":{}}}`,
	)
	text := responses[0]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "howl-go") || !strings.Contains(text, "Routing conventions") {
		t.Fatalf("conventions tool returned %d bytes that do not look like llms.txt", len(text))
	}
}

func TestMCPUnknownToolIsAResultNotATransportError(t *testing.T) {
	responses := exchange(t, t.TempDir(),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"howl_nope","arguments":{}}}`,
	)
	result := responses[0]["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("result = %v — a failing tool must come back as an error result the model can read", result)
	}
	if _, isTransportError := responses[0]["error"]; isTransportError {
		t.Fatal("a bad tool name was reported as a JSON-RPC error")
	}
}

func TestMCPSurvivesAMalformedLine(t *testing.T) {
	responses := exchange(t, t.TempDir(),
		`not json at all`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	)
	if len(responses) != 2 {
		t.Fatalf("got %d responses; the session died on a bad line", len(responses))
	}
	if responses[0]["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Fatalf("first response = %v, want a parse error", responses[0])
	}
}

// ---------------------------------------------------------------------------
// Scaffolding
// ---------------------------------------------------------------------------

func TestScaffoldPageNaming(t *testing.T) {
	root := t.TempDir()
	if _, err := scaffold(root, request{Kind: "page", Path: "/blog/{article_id}", Client: true}); err != nil {
		t.Fatal(err)
	}
	// Brackets are impossible in a Go file name, so the parameter becomes the
	// stem with .dyn — and .client because the browser renders it too.
	want := filepath.Join(root, "client/pages/blog/article_id.dyn.client.templ")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("expected %s; got %s", want, tree(t, root))
	}
}

func TestScaffoldEndpointNaming(t *testing.T) {
	root := t.TempDir()
	if _, err := scaffold(root, request{Kind: "endpoint", Path: "/api/settings/purge", Name: "Purge", Method: "POST", Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "server/apis/settings/purge.post.api.go")
	body, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("expected %s; got %s", want, tree(t, root))
	}
	for _, needle := range []string{"package settings", `Roles: []string{"admin"}`, "api.Define(api.Spec["} {
		if !strings.Contains(string(body), needle) {
			t.Errorf("scaffolded endpoint is missing %q:\n%s", needle, body)
		}
	}
}

func TestScaffoldRefusesToOverwrite(t *testing.T) {
	root := t.TempDir()
	if _, err := scaffold(root, request{Kind: "page", Path: "/reports"}); err != nil {
		t.Fatal(err)
	}
	if _, err := scaffold(root, request{Kind: "page", Path: "/reports"}); err == nil {
		t.Fatal("scaffold overwrote an existing file")
	}
}

func tree(t *testing.T, root string) string {
	t.Helper()
	var out []string
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error { //nolint:errcheck
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	return strings.Join(out, ", ")
}

// A page importing db is the same mistake as importing core/app, and it fails
// the same two ways: the page tree stops being leaves, and database/sql lands
// in the wasm build.
func TestPageImportingDBIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/reports/index.templ": `package reports

import "github.com/mirairoad/howl-go/db"

templ Reports() {
	<h1>{ db.IDPath }</h1>
}
`,
	})
	found := rules(runCheck(root, false))
	d, ok := found["page-imports-db"]
	if !ok {
		t.Fatalf("page-imports-db not reported: %+v", found)
	}
	if d.Level != "error" || d.Line == 0 {
		t.Errorf("diagnostic = %+v", d)
	}
}

// Defaults on a value receiver satisfies the interface, so the service calls
// it — and every default is written to a copy. Nothing fails; the field is
// just empty forever, which is exactly the class of bug this command exists
// for.
func TestCollectionValueReceiverDefaultsIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"server/store/users.go": `package store

import "github.com/mirairoad/howl-go/db"

type User struct {
	db.Doc
	Plan string ` + "`json:\"plan\"`" + `
}

func (u User) Defaults() {
	if u.Plan == "" {
		u.Plan = "free"
	}
}
`,
	})
	found := rules(runCheck(root, false))
	d, ok := found["collection-value-receiver"]
	if !ok {
		t.Fatalf("collection-value-receiver not reported: %+v", found)
	}
	if d.Level != "error" {
		t.Errorf("level = %q, want error", d.Level)
	}
	if !strings.Contains(d.Fix, "*User") {
		t.Errorf("fix = %q, want the pointer receiver", d.Fix)
	}
}

func TestPointerReceiverDefaultsPasses(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"server/store/users.go": `package store

import "github.com/mirairoad/howl-go/db"

type User struct {
	db.Doc
	Plan string ` + "`json:\"plan\"`" + `
}

func (u *User) Defaults() { u.Plan = "free" }
`,
	})
	if _, reported := rules(runCheck(root, false))["collection-value-receiver"]; reported {
		t.Error("a pointer receiver was reported")
	}
}

// A value-receiver Defaults on a struct that is not a document is somebody
// else's business.
func TestValueReceiverOnANonDocumentIsIgnored(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"server/store/config.go": `package store

import "github.com/mirairoad/howl-go/db"

type Settings struct {
	Theme string
}

func (s Settings) Defaults() { s.Theme = "dark" }

type User struct {
	db.Doc
}
`,
	})
	if _, reported := rules(runCheck(root, false))["collection-value-receiver"]; reported {
		t.Error("a non-document struct was reported")
	}
}

// ---------------------------------------------------------------------------
// Reactivity and lifecycle
// ---------------------------------------------------------------------------

// Mount runs in a scope, so an effect or a listener registered there is
// released when the page leaves. No Unmount, no kept stop func — and no
// diagnostic for their absence, because there is nothing to leak.
func TestMountThatRegistersNeedsNoUnmount(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/todos/index.client.templ": `package todos

templ Page() {
	<ul id="list"></ul>
}

func Mount() {
	signal.Effect(repaint)
	dom.Root().Delegate("click", "[data-add]", add)
}
`,
	})
	if result := runCheck(root, false); !result.OK || result.Warnings != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

// Mount that only reads is fine. The metrics page in the toy app logs a row
// count and fetches once; demanding an Unmount there would be ceremony, and a
// rule that fires on correct code is a rule people turn off.
func TestMountThatRegistersNothingIsFine(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/metrics/index.client.templ": `package metrics

templ Page() {
	<table></table>
}

func Mount() {
	dom.Log("rows:", len(dom.Root().QueryAll("tr")))
}
`,
	})
	if result := runCheck(root, false); !result.OK || result.Warnings != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

// The pre-scope habit: SetHTML, then loop over the new rows binding a
// listener to each. It still works, it just does per repaint what one
// delegated listener does once.
func TestListenerReboundPerRowIsAWarning(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/x/index.client.templ": `package x

templ Page() {
	<div></div>
}

func Mount() {
	signal.Effect(repaint)
}

func repaint() {
	dom.Root().Query("[data-list]").SetHTML(html)
	for _, btn := range dom.Root().QueryAll("[data-del]") {
		id := btn.Attr("data-del")
		btn.On("click", func(dom.Event) { del(id) })
	}
}
`,
	})
	d, ok := rules(runCheck(root, false))["listener-rebound-per-row"]
	if !ok {
		t.Fatal("per-row rebinding was not reported")
	}
	if d.Level != "warning" {
		t.Errorf("level = %q, want warning", d.Level)
	}
}

// The scope closes when Mount returns. A goroutine that registers afterwards
// is the leak the scope was meant to end, back under a different spelling.
func TestRegistrationInGoroutineIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/pages/x/index.client.templ": `package x

templ Page() {
	<div></div>
}

func Mount() {
	go func() {
		sn, _ := load()
		store.HydrateTodos(sn)
		signal.Effect(repaint)
	}()
}
`,
	})
	d, ok := rules(runCheck(root, false))["register-in-goroutine"]
	if !ok {
		t.Fatal("a registration inside a goroutine was accepted")
	}
	if d.Line != 11 {
		t.Errorf("line = %d, want 11 (the signal.Effect line)", d.Line)
	}
}

// Unmount runs for the outgoing route even when its Mount never did.
func TestUnmountCloseWithoutGuardIsAWarning(t *testing.T) {
	page := func(unmount string) map[string]string {
		return map[string]string{
			"client/pages/app.templ": goodShell,
			"client/pages/x/index.client.templ": `package x

templ Page() {
	<div></div>
}

var stop chan struct{}

func Mount() { stop = make(chan struct{}) }

` + unmount,
		}
	}
	if _, ok := rules(runCheck(project(t, page("func Unmount() {\n\tclose(stop)\n}\n")), false))["unmount-close-unguarded"]; !ok {
		t.Fatal("an unguarded close in Unmount was accepted")
	}
	guarded := "func Unmount() {\n\tif stop != nil {\n\t\tclose(stop)\n\t\tstop = nil\n\t}\n}\n"
	if _, ok := rules(runCheck(project(t, page(guarded)), false))["unmount-close-unguarded"]; ok {
		t.Fatal("a guarded close was reported")
	}
}

// Signals are package-level. A handler writing one is not a slow path or a
// stale read — it is two requests writing one variable.
func TestServerImportingSignalIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"server/apis/metrics.api.go": `package apis

import "github.com/mirairoad/howl-go/core/signal"

var Live = signal.Of(0)
`,
	})
	if _, ok := rules(runCheck(root, false))["server-imports-signal"]; !ok {
		t.Fatal("server-side signal write was accepted")
	}
}

// core/observe is the server's seam. Under client/ it compiles into the wasm
// build, where a span has nothing behind it; on the server it is the point.
func TestClientImportingObserveIsAnError(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/store/metrics.go": `package store

import "github.com/mirairoad/howl-go/core/observe"

func Load() { observe.Start(nil, "load") }
`,
		"server/apis/metrics.api.go": `package apis

import "github.com/mirairoad/howl-go/core/observe"

func load() { observe.Start(nil, "load") }
`,
	})
	found := rules(runCheck(root, false))
	if d, ok := found["client-imports-observe"]; !ok || d.File != "client/store/metrics.go" {
		t.Fatalf("a client import of core/observe was accepted, or reported on the wrong file: %+v", d)
	}
	for _, d := range runCheck(root, false).Diagnostics {
		if d.Rule == "client-imports-observe" && d.File != "client/store/metrics.go" {
			t.Fatalf("the server's import was reported: %+v", d)
		}
	}
}

// The store is imported by pages, and pages compile for wasm. database/sql in
// here surfaces as a link error naming a package the author never wrote down.
func TestStoreMustCompileForWasm(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/store/todos.go": `package store

import "database/sql"

var db *sql.DB
`,
	})
	if _, ok := rules(runCheck(root, false))["store-not-portable"]; !ok {
		t.Fatal("a server-only import in the store was accepted")
	}
}

// Its tests are not the store. go build never compiles a _test.go file, so one
// that reads a stylesheet off disk with os takes nothing into the wasm build —
// and the same import in the store itself still does.
func TestStoreTestsMayUseTheServer(t *testing.T) {
	root := project(t, map[string]string{
		"client/pages/app.templ": goodShell,
		"client/store/theme.go":  "package store\n\ntype Theme string\n",
		"client/store/theme_test.go": `package store

import (
	"os"
	"testing"
)

func TestPalette(t *testing.T) {
	if _, err := os.ReadFile("../styles/global.css"); err != nil {
		t.Skip()
	}
}
`,
	})
	if d, ok := rules(runCheck(root, false))["store-not-portable"]; ok {
		t.Fatalf("a store test was reported for importing os: %+v", d)
	}
}

func TestClientTemplateCannotReadProcessRuntime(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/dashboard/index.client.templ": `package dashboard

import "runtime"

templ Page() { <span>{ runtime.Version() }</span> }
`,
	})
	d, ok := rules(runCheck(root, false))["client-runtime-global"]
	if !ok || d.Level != "error" {
		t.Fatalf("runtime global was accepted: %#v", d)
	}
}

// A section marked on its layout has no .client in any file name, and its pages
// are in both binaries all the same — once they take their Data.
func TestClientSafetyKnowsAMarkedSection(t *testing.T) {
	check := func(page string) bool {
		root := project(t, map[string]string{
			"go.mod":                              "module example.com/app\n\ngo 1.25\n",
			"client/pages/app.templ":              goodShell,
			"client/pages/dashboard/layout.templ": "package dashboard\n\n//howl:client\n\ntempl Layout() { { children... } }\n",
			"client/pages/dashboard/clients/id.dyn.templ": "package clients\n\nimport \"runtime\"\n\ntype Data struct{ Name string }\n\n" +
				page + " { <span>{ runtime.Version() }</span> }\n",
		})
		_, reported := rules(runCheck(root, false))["client-runtime-global"]
		return reported
	}
	if !check("templ Client(d Data)") {
		t.Error("a page the browser draws may read the process it runs in")
	}
	if check("templ Client()") {
		t.Error("a page that stays on the server was held to the browser's rules")
	}
}

func TestClientSafetyTraversesLayoutAndSharedComponents(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/dashboard/layout.templ": `package dashboard

import "example.com/app/client/ui"

templ Layout() { @ui.Footer() { children... } }
`,
		"client/pages/dashboard/index.client.templ": `package dashboard

templ Page() { <p>ok</p> }
`,
		"client/ui/footer.templ": `package ui

import "example.com/app/internal/build"

templ Footer() { <span>{ build.Tag() }</span> }
`,
		"internal/build/build.go": `package build

func Tag() string { return "dev" }
`,
	})
	d, ok := rules(runCheck(root, false))["client-imports-server-package"]
	if !ok || d.Level != "error" {
		t.Fatalf("transitive server state import was accepted: %#v", d)
	}
}

// What the browser's build leaves out is not on its render surface: a page's
// test, which imports the server, and a file built for the server alone. The
// same import in a file the browser compiles is still an error.
func TestClientSafetyReadsOnlyWhatTheBrowserCompiles(t *testing.T) {
	files := func(name, constraint string) map[string]string {
		return map[string]string{
			"go.mod":                          "module example.com/app\n\ngo 1.25\n",
			"client/pages/app.templ":          goodShell,
			"client/pages/index.client.templ": "package pages\n\ntempl Page() { <p>ok</p> }\n",
			"client/pages/" + name:            constraint + "package pages\n\nimport _ \"example.com/app/server/boot\"\n",
			"server/boot/boot.go":             "package boot\n\nimport _ \"os\"\n",
		}
	}
	for _, c := range []struct {
		name, constraint string
		compiled         bool
	}{
		{"index_test.go", "", false},
		{"table.go", "//go:build !js\n\n", false},
		{"table_linux.go", "", false},
		{"table.go", "", true},
		{"table.go", "//go:build js\n\n", true},
	} {
		_, found := rules(runCheck(project(t, files(c.name, c.constraint)), false))["client-imports-server-package"]
		if found != c.compiled {
			t.Errorf("%s %q importing the server: an error is %v, want %v", c.name, strings.TrimSpace(c.constraint), found, c.compiled)
		}
	}
}

func TestClientRoutePackageNamedConfigIsNotServerState(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/index.client.templ": `package pages

import "example.com/app/client/pages/settings/config"

templ Page() { @config.Page() }
`,
		"client/pages/settings/config/index.templ": `package config

templ Page() { <p>configuration</p> }
`,
	})
	for _, d := range runCheck(root, false).Diagnostics {
		if d.Rule == "client-imports-server-package" {
			t.Fatalf("client route package name produced a server-state error: %#v", d)
		}
	}
}

// A comment about the mark is not the mark.
func TestAMentionOfHowlServerMarksNothing(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/index.client.templ": `package pages

import "example.com/app/client/store"

templ Page() { <span>{ store.Name }</span> }
`,
		"client/store/store.go": `package store

// Name is declared here and not in internal/names, which is
// //howl:server.
const Name = "ada"
`,
	})
	if d, ok := rules(runCheck(root, false))["client-imports-server-package"]; ok {
		t.Fatalf("a comment made a package the server's: %#v", d)
	}
}

func TestHowlServerPackageCannotReachClientRoute(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/index.client.templ": `package pages

import "example.com/app/internal/meta"

templ Page() { <span>{ meta.Value() }</span> }
`,
		"internal/meta/meta.go": `//howl:server
package meta

func Value() string { return "server" }
`,
	})
	if _, ok := rules(runCheck(root, false))["client-imports-server-package"]; !ok {
		t.Fatal("a //howl:server package reached a client route")
	}
}

// ---------------------------------------------------------------------------
// Component references
// ---------------------------------------------------------------------------

const componentsPkg = `package components

templ SettingsShell(title string) {
	<div>{ title }</div>
}

templ card(label string) {
	<article>{ label }</article>
}
`

func componentProject(t *testing.T, page string) string {
	t.Helper()
	return project(t, map[string]string{
		"go.mod":                            "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ":            goodShell,
		"client/components/shell.templ":     componentsPkg,
		"client/pages/settings/index.templ": page,
	})
}

// The error this framework reports worst. templ emits no //line directives, so
// the compiler names a generated file at a line that exists in no source —
// after two generators have run. Here it is the line that was typed.
func TestUnknownComponentIsFoundBeforeTheCompiler(t *testing.T) {
	root := componentProject(t, `package settings

import "example.com/app/client/components"

templ Page() {
	@components.SettingsShel("Settings")
}
`)
	d, ok := rules(runCheck(root, false))["unknown-component"]
	if !ok {
		t.Fatal("an undefined component reference was accepted")
	}
	if d.Line != 6 {
		t.Errorf("line = %d, want 6 — the point of this rule is the line", d.Line)
	}
	// A typo and a wrong package look identical to the compiler.
	if !strings.Contains(d.Fix, "SettingsShell") {
		t.Errorf("no suggestion: %q", d.Fix)
	}
}

func TestComponentArityIsChecked(t *testing.T) {
	root := componentProject(t, `package settings

import "example.com/app/client/components"

templ Page() {
	@components.SettingsShell("Settings", "extra")
}
`)
	if _, ok := rules(runCheck(root, false))["component-arity"]; !ok {
		t.Fatal("a call with the wrong number of arguments was accepted")
	}
}

// Go's export rule is the case of the first letter, and templ inherits it —
// which is not obvious when both files are in the same client/ tree.
func TestUnexportedComponentAcrossPackages(t *testing.T) {
	root := componentProject(t, `package settings

import "example.com/app/client/components"

templ Page() {
	@components.card("nope")
}
`)
	if _, ok := rules(runCheck(root, false))["unexported-component"]; !ok {
		t.Fatal("a lowercase component was accepted from another package")
	}
}

// An unexported component used inside its own package is the normal case — a
// layout's nav link, a row helper. A rule that fires here is a rule that gets
// switched off.
func TestUnexportedComponentInItsOwnPackageIsFine(t *testing.T) {
	root := componentProject(t, `package settings

templ Page() {
	@row("a")
	@row("b")
}

templ row(label string) {
	<li>{ label }</li>
}
`)
	if result := runCheck(root, false); !result.OK {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

// Arguments contain commas: struct literals, JSON blobs, func literals. A rule
// that counts them naively reports working code.
func TestArgumentCountingSurvivesCommas(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/ui/ui.templ": `package ui

templ Island(name, props string) {
	<div data-island={ name }>{ children... }</div>
}

templ Rows(items []Row, fn func(Row) string) {
	<tbody></tbody>
}
`,
		"client/pages/index.templ": `package pages

import "example.com/app/client/ui"

templ Page() {
	@ui.Island("counter", ` + "`" + `{"start":10,"label":"a, b"}` + "`" + `)
	@ui.Rows([]ui.Row{{Name: "a", Value: 1}}, func(r ui.Row) string { return r.Name })
}
`,
	})
	if result := runCheck(root, false); !result.OK {
		t.Fatalf("commas inside arguments were counted as arguments: %#v", result.Diagnostics)
	}
}

// A local variable holding a component reads exactly like a qualified call.
// It cannot be resolved from here, so it must not be reported.
func TestMethodCallOnAValueIsNotAComponentReference(t *testing.T) {
	root := componentProject(t, `package settings

templ Page() {
	{{ r := current(ctx) }}
	@r.Component()
}
`)
	if result := runCheck(root, false); !result.OK {
		t.Fatalf("a method call was read as a package reference: %#v", result.Diagnostics)
	}
}

// ---------------------------------------------------------------------------
// Cost in the wrong place
// ---------------------------------------------------------------------------

// The lifecycle code that matters lives in .templ files, beside markup that is
// not Go. These rules only reach it because the templ blocks are blanked and
// the rest is parsed — at the original line numbers.
func TestPerformanceRulesReachTemplFiles(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/dash/index.client.templ": `package dash

import (
	"net/http"
	"regexp"
)

templ Page() {
	<ul data-list>
		for _, r := range rows() {
			<li>{ r }</li>
		}
	</ul>
}

func Mount() {}

func Unmount() {}

func repaint(names []string) {
	html := ""
	for _, name := range names {
		resp, _ := http.Get("/api/row")
		defer resp.Body.Close()
		html += regexp.MustCompile("[*]").ReplaceAllString(name, "")
	}
	_ = html
}
`,
	})
	got := rules(runCheck(root, false))
	for _, rule := range []string{"request-in-loop", "defer-in-loop", "concat-in-loop", "regexp-recompiled"} {
		d, ok := got[rule]
		if !ok {
			t.Errorf("%s did not fire", rule)
			continue
		}
		if d.Level != "warning" {
			t.Errorf("%s is %s; a judgement call that fails a build is a rule people delete", rule, d.Level)
		}
		// The templ block above is 8 lines long. A line number that ignored it
		// would point into the markup.
		if d.Line < 20 {
			t.Errorf("%s reported line %d; the templ block was not accounted for", rule, d.Line)
		}
	}
}

// An accumulator declared inside the loop is one short string per iteration,
// not a quadratic append. Reporting it would make the rule noise.
func TestConcatDeclaredInsideTheLoopIsFine(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/index.templ": `package pages

templ Page() {
	<div></div>
}

func describe(items []string) []string {
	var out []string
	for _, item := range items {
		extra := ""
		if item != "" {
			extra += " +set"
		}
		out = append(out, item+extra)
	}
	return out
}
`,
	})
	if result := runCheck(root, false); !result.OK || result.Warnings != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

// A table-driven test is a loop of deliberate single queries, and a test helper
// is not a hot path.
func TestPerformanceRulesSkipTests(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		// Not named _test.go on purpose: a conformance suite is ordinary code
		// that happens to take a *testing.T.
		"server/store/conformance.go": `package store

import (
	"context"
	"testing"

	"github.com/mirairoad/howl-go/db"
)

func Run(t *testing.T, ctx context.Context, s *db.Service[User, *User]) {
	for _, name := range []string{"a", "b"} {
		if _, err := s.Find(ctx, db.Query{Where: db.Eq("name", name)}); err != nil {
			t.Fatal(err)
		}
	}
}
`,
	})
	if _, ok := rules(runCheck(root, false))["query-in-loop"]; ok {
		t.Fatal("a table-driven test was reported as an N+1")
	}
}

// A pattern built from a value cannot be hoisted, so telling someone to hoist
// it is advice they cannot take.
func TestDynamicRegexpOutsideALoopIsFine(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"client/pages/index.templ": `package pages

import "regexp"

templ Page() {
	<div></div>
}

func find(name, body string) bool {
	return regexp.MustCompile("^" + regexp.QuoteMeta(name) + "$").MatchString(body)
}
`,
	})
	if result := runCheck(root, false); result.Warnings != 0 {
		t.Fatalf("reported %#v", result.Diagnostics)
	}
}

// The N+1 the filter grammar exists to avoid.
func TestQueryInLoopIsReported(t *testing.T) {
	root := project(t, map[string]string{
		"go.mod":                 "module example.com/app\n\ngo 1.25\n",
		"client/pages/app.templ": goodShell,
		"server/apis/users.api.go": `package apis

import (
	"context"

	"github.com/mirairoad/howl-go/db"
)

func load(ctx context.Context, s *db.Service[User, *User], ids []string) []User {
	var out []User
	for _, id := range ids {
		u, err := s.Get(ctx, id)
		if err == nil {
			out = append(out, u)
		}
	}
	return out
}
`,
	})
	if _, ok := rules(runCheck(root, false))["query-in-loop"]; !ok {
		t.Fatal("an N+1 was accepted")
	}
}

// Some loops are one statement per item and cannot be anything else: a hard
// delete DeleteWhere refuses to do in bulk, a patch whose value differs per row.
// A mark with its reason is how that is said — and the reason is required,
// because a bare mark is only a way to switch the rule off.
func TestQueryInLoopMarks(t *testing.T) {
	src := func(mark string) string {
		return `package apis

import (
	"context"

	"github.com/mirairoad/howl-go/db"
)

func erase(ctx context.Context, s *db.Service[User, *User], ids []string) error {
	for _, id := range ids {
` + mark + `
	}
	return nil
}
`
	}
	for _, c := range []struct {
		name, mark string
		reported   bool
	}{
		{"a reason on the line above", "\t\t//howl:query-in-loop DeleteWhere only soft-deletes, and an erasure has to be hard\n\t\tif err := s.Delete(ctx, id, db.Hard()); err != nil {\n\t\t\treturn err\n\t\t}", false},
		{"a reason at the end of the line", "\t\tif err := s.Delete(ctx, id, db.Hard()); err != nil { //howl:query-in-loop an erasure has to be hard\n\t\t\treturn err\n\t\t}", false},
		{"no reason", "\t\t//howl:query-in-loop\n\t\tif err := s.Delete(ctx, id, db.Hard()); err != nil {\n\t\t\treturn err\n\t\t}", true},
		{"a mark two lines away", "\t\t//howl:query-in-loop it is fine\n\n\t\tif err := s.Delete(ctx, id, db.Hard()); err != nil {\n\t\t\treturn err\n\t\t}", true},
		{"a string that spells the mark", "\t\t_ = \"//howl:query-in-loop a string, not a comment\"; if err := s.Delete(ctx, id, db.Hard()); err != nil {\n\t\t\treturn err\n\t\t}", true},
	} {
		root := project(t, map[string]string{
			"go.mod":                   "module example.com/app\n\ngo 1.25\n",
			"client/pages/app.templ":   goodShell,
			"server/apis/erase.api.go": src(c.mark),
		})
		d, reported := rules(runCheck(root, false))["query-in-loop"]
		if reported != c.reported {
			t.Errorf("%s: reported = %v, want %v (%+v)", c.name, reported, c.reported, d)
		}
		if c.name == "no reason" && !strings.Contains(d.Message, "no reason") {
			t.Errorf("a mark without a reason is reported as a plain N+1, which does not say what is missing: %q", d.Message)
		}
	}
}

// The regression this stripper was written for, found by running the check
// against the repository the rule was written for: a comment saying
// "Permit is api.Config.Permit:" satisfied the wiring test, so the rule went
// quiet and reported nothing. A check that can be switched off by prose is
// worse than no check, because somebody is relying on it.
func TestProseIsNotWiring(t *testing.T) {
	endpoint := `package apis

import "github.com/mirairoad/howl-go/core/api"

var Purge = api.Define(api.Spec[api.None, api.None, api.None]{
	Name:        "Purge",
	Roles:       []string{"admin"},
	Permissions: []api.Permission{store.SettingsPurge},
	Handler:     func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`
	// Both halves described and neither wired, in every shape prose takes.
	root := project(t, map[string]string{
		"server/apis/purge.post.api.go": endpoint,
		"service.go": `package app

// Permit is api.Config.Permit: an endpoint declares permissions, this decides.
/* Authorize: the application's own layer. */
const doc = "Permit: and Authorize: in a string are not wiring either"
`,
	})
	found := rules(runCheck(root, false))
	if _, ok := found["permissions-unwired"]; !ok {
		t.Error("a comment mentioning Permit: was read as wiring")
	}
	if _, ok := found["roles-unwired"]; !ok {
		t.Error("a comment mentioning Authorize: was read as wiring")
	}
}

// And the other direction: a commented-out declaration is not a declaration, so
// it must not send somebody off to wire a layer nothing asks for.
func TestACommentedOutGateIsNotAGate(t *testing.T) {
	root := project(t, map[string]string{"server/apis/open.api.go": `package apis

import "github.com/mirairoad/howl-go/core/api"

var Open = api.Define(api.Spec[api.None, api.None, api.None]{
	Name: "Open",
	// Roles:       []string{"admin"},
	// Permissions: []api.Permission{store.SettingsPurge},
	Handler: func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`})
	found := rules(runCheck(root, false))
	if _, ok := found["roles-unwired"]; ok {
		t.Error("a commented-out Roles line was read as a gate")
	}
	if _, ok := found["permissions-unwired"]; ok {
		t.Error("a commented-out Permissions line was read as a gate")
	}
}

// A // inside a string literal is not a comment, and blanking from there would
// swallow the rest of the line — including the wiring that follows it.
func TestAStringIsNotAComment(t *testing.T) {
	root := project(t, map[string]string{
		"server/apis/purge.post.api.go": `package apis

import "github.com/mirairoad/howl-go/core/api"

var Purge = api.Define(api.Spec[api.None, api.None, api.None]{
	Name:  "Purge",
	Roles: []string{"admin"},
	Handler: func(r *api.Request[api.None, api.None]) (api.None, error) { return api.None{}, nil },
})
`,
		"main.go": `package main

const home = "https://example.com/docs" // the trailing comment
var raw = ` + "`a raw string with // in it`" + `

func main() {
	api.Register(mux, api.Config{Authorize: bearer(token)}, apis.FsApiRoutes()...)
}
`,
	})
	if _, ok := rules(runCheck(root, false))["roles-unwired"]; ok {
		t.Fatal("wiring after a string containing // was not seen")
	}
}
