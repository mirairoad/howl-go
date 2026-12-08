package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWatchedSkipsGeneratedBuildArtifacts(t *testing.T) {
	for _, name := range []string{"fsroutes_gen.go", "api_gen.go", "app_templ.go", "views.wasm", "wasm_exec.js"} {
		if watched(name) {
			t.Errorf("watched(%q) = true; generated output would trigger a rebuild loop", name)
		}
	}
	for _, name := range []string{"main.go", "index.client.templ", "guard.js"} {
		if !watched(name) {
			t.Errorf("watched(%q) = false; source changes would be missed", name)
		}
	}
}

// A -pre step that writes a watched file used to be its own next change:
// rebuild, write, rebuild, without end. What it wrote belongs to the build
// that ran it.
func TestWhatPreWritesIsNotTheNextChange(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := &devServer{root: root, cache: &buildCache{}, pre: "echo 'package docs' > generated.templ"}
	before := d.scan()

	if out, err := d.runPre(); err != nil {
		t.Fatalf("pre: %v\n%s", err, out)
	}
	if len(diff(before, d.scan())) != 1 {
		t.Fatal("the step wrote nothing the watcher can see; this test proves nothing")
	}
	if changed := diff(d.afterPre, d.scan()); len(changed) != 0 {
		t.Fatalf("after the build, the watcher would see %v and rebuild again", changed)
	}

	// A save after the step is still a change.
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main // edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed := diff(d.afterPre, d.scan()); len(changed) != 1 {
		t.Fatalf("a save during the build was swallowed: changed = %v", changed)
	}
}
