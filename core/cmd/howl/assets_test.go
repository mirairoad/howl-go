package main

import (
	"bytes"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDevBuildsCarryTheTagAndKeepTheApplicationsOwn(t *testing.T) {
	for goflags, want := range map[string]string{
		"":                              "howldev",
		"-mod=mod":                      "howldev",
		"-tags=sqlite_fts5":             "howldev,sqlite_fts5",
		"-mod=mod --tags=a,b -trimpath": "howldev,a,b",
	} {
		t.Setenv("GOFLAGS", goflags)
		if got := devTags(); got != want {
			// -tags on the command line replaces GOFLAGS's rather than adding
			// to it, so dropping these builds a different application under
			// the dev server than under `go build`.
			t.Errorf("GOFLAGS=%q: -tags %s, want %s", goflags, got, want)
		}
	}
}

func TestScaffoldAssetsWritesThePair(t *testing.T) {
	root := t.TempDir()
	out, err := scaffold(root, request{Kind: "assets"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "client.Public()") {
		t.Errorf("the scaffold does not say what to do with what it wrote:\n%s", out)
	}
	for name, constraint := range map[string]string{
		"client/assets.go":     "//go:build !howldev\n",
		"client/assets_dev.go": "//go:build howldev\n",
	} {
		body, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		// First line, or it is a comment and both files are in both builds.
		if !bytes.HasPrefix(body, []byte(constraint)) {
			t.Errorf("%s does not open with %q", name, strings.TrimSpace(constraint))
		}
		if formatted, err := format.Source(body); err != nil || !bytes.Equal(formatted, body) {
			t.Errorf("%s is not gofmt-clean (err=%v)", name, err)
		}
	}
	// And the rule that sends people here is satisfied by what it writes.
	if d, ok := rules(runCheck(root, false))["embed-in-dev"]; ok {
		t.Fatalf("the scaffold's own output is reported: %+v", d)
	}
}

// A twin beside an embed file that is still in every build is two Public
// functions in the dev build: the scaffold would have broken the application
// it was asked to help.
func TestScaffoldAssetsNeverLeavesTwoPublicsInOneBuild(t *testing.T) {
	for _, existing := range []string{"client/assets.go", "client/assets_dev.go"} {
		root := project(t, map[string]string{existing: "package client\n"})
		_, err := scaffold(root, request{Kind: "assets"})
		if err == nil {
			t.Fatalf("overwrote, or wrote around, an existing %s", existing)
		}
		if existing == "client/assets.go" && !strings.Contains(err.Error(), "//go:build !howldev") {
			t.Errorf("refused without saying what the one line is: %v", err)
		}
		entries, _ := os.ReadDir(filepath.Join(root, "client"))
		if len(entries) != 1 {
			t.Fatalf("%s existed and the scaffold still wrote beside it", existing)
		}
	}
}

// The application that already had client/assets.go — every one with a desktop
// shell — adds the constraint and needs only the other half.
func TestScaffoldAssetsCompletesAConstrainedEmbed(t *testing.T) {
	const mine = "//go:build !howldev\n\npackage client\n\n// hand-written, and staying that way\n"
	root := project(t, map[string]string{"client/assets.go": mine})
	out, err := scaffold(root, request{Kind: "assets"})
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "client/assets.go")); string(body) != mine {
		t.Fatal("rewrote a file the application owns")
	}
	if _, err := os.Stat(filepath.Join(root, "client/assets_dev.go")); err != nil {
		t.Fatal("did not write the twin")
	}
	if strings.Contains(out, "wrote client/assets.go") {
		t.Errorf("claims to have written a file it left alone:\n%s", out)
	}
}

// The pair has to mean the same thing to its caller in both builds, and the
// only thing that can say so is the compiler.
func TestScaffoldedAssetsCompileInBothBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go build twice")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain on PATH")
	}
	root := project(t, map[string]string{
		"go.mod":                "module example.com/app\n\ngo 1.21\n",
		"client/public/app.css": "body{}\n",
		"main.go": `package main

import (
	"io/fs"
	"os"

	"example.com/app/client"
)

func main() {
	if _, err := fs.ReadFile(client.Public(), "app.css"); err != nil {
		println(err.Error())
		os.Exit(1)
	}
}
`,
	})
	if _, err := scaffold(root, request{Kind: "assets"}); err != nil {
		t.Fatal(err)
	}
	for _, build := range []struct {
		name string
		tags []string
		env  string
	}{
		{"go build", nil, ""},
		// The directory moves after the build: only the dev binary may notice.
		{"howl dev", []string{"-tags", devTag}, "HOWL_PUBLIC_DIR=" + filepath.Join(root, "client", "public")},
	} {
		bin := filepath.Join(t.TempDir(), "app")
		cmd := exec.Command("go", append(append([]string{"build"}, build.tags...), "-o", bin, ".")...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", build.name, err, out)
		}
		run := exec.Command(bin)
		run.Dir = t.TempDir() // not the module: an embedded file needs no disk, and a dev one is told where
		run.Env = append(os.Environ(), build.env)
		if out, err := run.CombinedOutput(); err != nil {
			t.Fatalf("%s: the binary could not read app.css through client.Public(): %s", build.name, out)
		}
	}
}

func TestEmbedInDev(t *testing.T) {
	for name, tc := range map[string]struct {
		file, body string
		line       int // 0: not reported
	}{
		"from main":              {"main.go", "package main\n\nimport \"embed\"\n\n//go:embed client/public\nvar publicFS embed.FS\n", 5},
		"from the package above": {"client/assets.go", "package client\n\n//go:embed public\nvar publicFS embed.FS\n", 3},
		"all: and a glob":        {"client/assets.go", "package client\n\n//go:embed all:public/*\nvar publicFS embed.FS\n", 3},
		"one file of it":         {"main.go", "package main\n\n//go:embed client/public/app.css\nvar css string\n", 3},
		"among other patterns":   {"main.go", "package main\n\n//go:embed migrations client/public\nvar files embed.FS\n", 3},
		"the whole of client":    {"main.go", "package main\n\n//go:embed client\nvar files embed.FS\n", 3},
		"an app in a subfolder":  {"apps/web/main.go", "package main\n\n//go:embed client/public\nvar publicFS embed.FS\n", 3},

		"behind the constraint":      {"client/assets.go", "//go:build !howldev\n\npackage client\n\n//go:embed public\nvar publicFS embed.FS\n", 0},
		"something else":             {"internal/ingest/analytics.go", "package ingest\n\n//go:embed track.js\nvar track string\n", 0},
		"another public":             {"docs/site.go", "package docs\n\n//go:embed public\nvar site embed.FS\n", 0},
		"a test":                     {"client/assets_test.go", "package client\n\n//go:embed public\nvar publicFS embed.FS\n", 0},
		"a mention, not a directive": {"main.go", "package main\n\n// the //go:embed client/public line moved to client/assets.go\n", 0},
	} {
		root := project(t, map[string]string{"client/pages/app.templ": goodShell, tc.file: tc.body})
		d, ok := rules(runCheck(root, false))["embed-in-dev"]
		switch {
		case tc.line == 0 && ok:
			t.Errorf("%s: reported %s:%d, and nothing there embeds client/public into a dev build", name, d.File, d.Line)
		case tc.line != 0 && !ok:
			t.Errorf("%s: %s embeds client/public into every dev build and was not reported", name, tc.file)
		case tc.line != 0 && (d.Line != tc.line || d.Level != "warning" || d.File != tc.file):
			t.Errorf("%s: got %s:%d [%s], want %s:%d [warning]", name, d.File, d.Line, d.Level, tc.file, tc.line)
		}
	}
}
