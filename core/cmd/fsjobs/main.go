// Command fsjobs turns a directory of job files into a registerable table, at
// build time.
//
//	server/jobs/tasks/welcome.job.go      var Welcome = jobs.Define(jobs.Spec[WelcomeData]{Name: "user.welcome", …})
//	server/jobs/scheduled/digest.job.go   var Digest  = jobs.Define(jobs.Spec[jobs.None]{Name: "digest.daily", …})
//
//	server/jobs/jobs_gen.go               func FsJobs() []jobs.Definition
//
// Every `*.job.go` file declaring `var Name = jobs.Define(jobs.Spec[D]{…})`
// becomes an entry, and the application registers the lot in one line:
//
//	h.Register(jobsdir.FsJobs()...)
//
// It is hound's jobDirs, as a build step. Hound imports every file in its job
// directories when the process starts; Go has no dynamic import, and the
// compensation is the one fsapis gets: a job that does not compile fails the
// build, and two jobs claiming the same event name are told so here rather
// than by a panic the first time the worker boots.
//
// The location on disk is organisation only. An endpoint's file name is its
// URL, because nothing else needs to know the URL before the table exists; a
// job's name is the event it is emitted under, and tasks.Welcome.Emit has to
// know it the moment the package initialises — so it stays in the Spec, as
// hound keeps it in defineJob.
//
// There are no file-name modifiers, and a dot in the name is therefore an
// error rather than a quiet part of it: `digest.cron.job.go` looks like it
// should mean something, and silently meaning nothing is how a convention
// rots.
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
)

type job struct {
	Var    string // the exported var holding the *jobs.Job[D]
	Name   string // Spec.Name, when it is a string literal
	Queue  string // Spec.Queue, when it is one
	Cron   string // the pattern of Repeat: jobs.Cron("…"), when it is one
	Data   string // the payload type, as written
	File   string // relative to the jobs root
	Dir    string // relative to the jobs root; "" at the root
	Import string // import path of Dir
	Alias  string // import alias in the generated file
}

var (
	pkgRe = regexp.MustCompile(`(?m)^package\s+([A-Za-z_]\w*)`)
	// Greedy to the last "]" before the literal's "{", as in fsapis: the
	// payload type can itself be generic or a slice.
	defineRe = regexp.MustCompile(`(?m)^var\s+([A-Z]\w*)\s*=\s*jobs\.Define\(\s*jobs\.Spec\[(.+)\]\s*\{`)
	// Anchored to the start of a line, so a `Name:` inside a nested literal
	// further in — a payload default, a log field — is not mistaken for the
	// Spec's.
	nameRe  = regexp.MustCompile(`(?m)^\s*Name:\s*"([^"]*)"`)
	queueRe = regexp.MustCompile(`(?m)^\s*Queue:\s*"([^"]*)"`)
	cronRe  = regexp.MustCompile("(?m)^\\s*Repeat:\\s*(?:jobs\\.Cron\\(|&jobs\\.Repeat\\{\\s*Pattern:\\s*)[\"`]([^\"`]*)[\"`]")
	// A line comment, to its end. Job files are prose-heavy, and a commented-
	// out Define or an example in a doc comment is not a job.
	commentRe = regexp.MustCompile(`(?m)^\s*//.*$`)
)

func main() {
	var dir, module, out, pkg, jobsPkg string
	flag.StringVar(&dir, "dir", "server/jobs", "root of the job tree")
	flag.StringVar(&module, "module", "", "import path of -dir (required)")
	flag.StringVar(&out, "out", "", "table to write (default <dir>/jobs_gen.go)")
	flag.StringVar(&pkg, "pkg", "", "package name for the table (default: the root package, or the last path element)")
	flag.StringVar(&jobsPkg, "jobs", "github.com/mirairoad/howl-go/core/jobs", "import path of the jobs package")
	flag.Parse()

	if module == "" {
		log.Fatal("fsjobs: -module is required (the import path of -dir)")
	}
	if out == "" {
		out = filepath.Join(dir, "jobs_gen.go")
	}

	found, rootPkg, err := crawl(dir, module)
	if err != nil {
		log.Fatal("fsjobs: ", err)
	}
	if pkg == "" {
		pkg = rootPkg
	}
	table, err := render(found, pkg, dir, jobsPkg)
	if err != nil {
		log.Fatal("fsjobs: ", err)
	}
	if err := os.WriteFile(out, table, 0o644); err != nil {
		log.Fatal("fsjobs: ", err)
	}
	for _, j := range found {
		when := j.Cron
		if when == "" {
			when = "on emit"
		}
		fmt.Printf("  %-28s %-12s %-14s %s\n", display(j.Name, "(not a literal)"), display(j.Queue, "default"), when, filepath.Join(dir, j.File))
	}
	fmt.Printf("%d jobs -> %s\n", len(found), out)
}

func display(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func crawl(root, module string) ([]job, string, error) {
	var found []job
	rootPkg := ""

	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		isJob := strings.HasSuffix(name, ".job.go")
		rel, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		if rel == "." {
			rel = ""
		}
		// The table lives in the root package, so any hand-written file there
		// names it — a job file, or a doc.go. The generated file is skipped:
		// its own package clause would otherwise pin a name -pkg can no longer
		// change.
		if !isJob && (rel != "" || strings.HasSuffix(name, "_gen.go")) {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if rel == "" {
			if m := pkgRe.FindSubmatch(src); m != nil {
				rootPkg = string(m[1])
			}
		}
		if !isJob {
			return nil
		}

		if base := strings.TrimSuffix(name, ".job.go"); strings.Contains(base, ".") {
			return fmt.Errorf("%s: unknown modifier %q — a job file is name.job.go; its queue, schedule and retries are fields of the Spec", p, base[strings.Index(base, ".")+1:])
		}

		code := commentRe.ReplaceAll(src, nil)
		matches := defineRe.FindAllSubmatchIndex(code, -1)
		if len(matches) == 0 {
			return fmt.Errorf("%s: no `var Name = jobs.Define(jobs.Spec[D]{…})` found", p)
		}
		if len(matches) > 1 {
			// One job per file is what makes the tree readable as a list of
			// what the worker does. Helpers and payload types are welcome.
			return fmt.Errorf("%s: %d jobs.Define calls; one job per file", p, len(matches))
		}
		m := matches[0]
		relFile, _ := filepath.Rel(root, p)
		j := job{
			Var:    string(code[m[2]:m[3]]),
			Data:   strings.TrimSpace(string(code[m[4]:m[5]])),
			File:   relFile,
			Dir:    rel,
			Import: module,
		}
		if rel != "" {
			j.Import = module + "/" + filepath.ToSlash(rel)
		}
		// From the Define onwards: whatever is declared above it — a payload
		// type with a Name field and a default — is not the Spec.
		body := code[m[1]:]
		if s := nameRe.FindSubmatch(body); s != nil {
			j.Name = string(s[1])
		}
		if s := queueRe.FindSubmatch(body); s != nil {
			j.Queue = string(s[1])
		}
		if s := cronRe.FindSubmatch(body); s != nil {
			j.Cron = string(s[1])
		}
		found = append(found, j)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if rootPkg == "" {
		rootPkg = filepath.Base(root)
	}

	sort.Slice(found, func(i, k int) bool {
		if found[i].Name != found[k].Name {
			return found[i].Name < found[k].Name
		}
		return found[i].File < found[k].File
	})

	// Two files, one event. Hound.Register would refuse it too — by
	// panicking when the worker starts, or, when both are on the same queue,
	// by quietly keeping the second handler. Neither is the place to find out.
	byName := map[string]string{}
	for _, j := range found {
		if j.Name == "" {
			continue
		}
		if first, dup := byName[j.Name]; dup {
			return nil, "", fmt.Errorf("event %q is defined twice: %s and %s — an event has one handler",
				j.Name, filepath.Join(root, first), filepath.Join(root, j.File))
		}
		byName[j.Name] = j.File
	}

	aliases := map[string]string{}
	for i := range found {
		if found[i].Dir == "" {
			continue
		}
		a, ok := aliases[found[i].Import]
		if !ok {
			a = fmt.Sprintf("j%d", len(aliases))
			aliases[found[i].Import] = a
		}
		found[i].Alias = a
	}
	return found, rootPkg, nil
}

func render(found []job, pkg, dir, jobsPkg string) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by core/cmd/fsjobs. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "// Source of truth is the directory tree under %s.\n\n", filepath.ToSlash(dir))
	fmt.Fprintf(&b, "package %s\n\n", pkg)

	imports := map[string]string{}
	for _, j := range found {
		if j.Alias != "" {
			imports[j.Alias] = j.Import
		}
	}
	aliases := make([]string, 0, len(imports))
	for a := range imports {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	// Named, because the root of the tree is conventionally package jobs too,
	// and an unnamed import of a package called jobs into a package called
	// jobs compiles and reads like a mistake.
	fmt.Fprintf(&b, "import (\n\thowljobs %q\n", jobsPkg)
	for _, a := range aliases {
		fmt.Fprintf(&b, "\t%s %q\n", a, imports[a])
	}
	fmt.Fprintf(&b, ")\n\n")

	fmt.Fprintf(&b, "// FsJobs is every job defined under %s.\n", filepath.ToSlash(dir))
	fmt.Fprintf(&b, "// Pass it to (*jobs.Hound).Register before Start.\n")
	fmt.Fprintf(&b, "func FsJobs() []howljobs.Definition {\n\treturn []howljobs.Definition{\n")
	for _, j := range found {
		ref := j.Var
		if j.Alias != "" {
			ref = j.Alias + "." + j.Var
		}
		fmt.Fprintf(&b, "\t\t%s.Definition(),", ref)
		if j.Name != "" {
			fmt.Fprintf(&b, " // %s", j.Name)
		}
		fmt.Fprintf(&b, "\n")
	}
	fmt.Fprintf(&b, "\t}\n}\n")

	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("generated table does not parse: %w\n%s", err, b.Bytes())
	}
	return out, nil
}
