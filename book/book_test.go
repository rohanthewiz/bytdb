//go:build unix

package book

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "write docs/book from src instead of comparing")

const (
	srcDir = "src"
	outDir = "../docs/book"
	seed   = "<!-- seed -->\n"

	// Long enough for a loaded CI machine; an example that needs more than a
	// second or two does not belong in the book.
	exampleTimeout = 2 * time.Minute
)

// helpers is sourced by every shell block (through BASH_ENV). Both report
// failure by printing, because a hidden block must print nothing.
const helpers = `
wait_for() { for _ in $(seq 150); do "$@" >/dev/null 2>&1 && return; sleep 0.1; done; echo "gave up waiting for: $*"; }
stop_server() { local p; p=$(cat "$1"); kill "$p"; for _ in $(seq 150); do kill -0 "$p" 2>/dev/null || return 0; sleep 0.1; done; echo "still running: $p"; }
`

// fence matches a fenced block: language, annotations, body.
var fence = regexp.MustCompile("(?ms)^```(\\w+)((?: [^\n]*)?)\n(.*?)^```[ \t]*$")

type block struct {
	start, end int // in chapter.text
	lang       string
	opts       map[string]string // "run" -> "", "db" -> "a.db"
	body       string
}

func (b block) has(opt string) bool { _, ok := b.opts[opt]; return ok }
func (b block) opt(name, def string) string {
	if v, ok := b.opts[name]; ok {
		return v
	}
	return def
}

// isProgram reports whether the block is Go to compile into the examples
// binary (file= blocks are built by the chapter's own shell blocks).
func (b block) isProgram() bool {
	return b.lang == "go" && (b.has("run") || b.has("frag") || b.has("check"))
}

type chapter struct {
	name   string // "16-transactions"
	text   string
	seeded bool
	blocks []block
	ports  map[string]string // port in the book -> port used
}

func (c *chapter) uses(command string) bool {
	return slices.ContainsFunc(c.blocks, func(b block) bool {
		return b.lang == "sh" && b.has("run") && regexp.MustCompile(`\b`+command+`\b`).MatchString(b.body)
	})
}

func loadChapters(t *testing.T) []*chapter {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(srcDir, "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no chapters in %s (%v)", srcDir, err)
	}
	var chs []*chapter
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		c := &chapter{name: strings.TrimSuffix(filepath.Base(f), ".md"), ports: map[string]string{}}
		c.text, c.seeded = strings.CutPrefix(string(raw), seed)
		for _, m := range fence.FindAllStringSubmatchIndex(c.text, -1) {
			b := block{start: m[0], end: m[1], lang: c.text[m[2]:m[3]], body: c.text[m[6]:m[7]], opts: map[string]string{}}
			for _, o := range strings.Fields(c.text[m[4]:m[5]]) {
				k, v, _ := strings.Cut(o, "=")
				b.opts[k] = v
			}
			c.blocks = append(c.blocks, b)
		}
		for _, p := range []string{"5433", "8080", "9090"} {
			if strings.Contains(c.text, p) {
				c.ports[p] = freePort(t)
			}
		}
		chs = append(chs, c)
	}
	return chs
}

// freePort picks below the ephemeral ranges of Linux and macOS: the port is
// used only after the examples are compiled, and an ephemeral one could go to
// some outgoing connection in the meantime.
func freePort(t *testing.T) string {
	t.Helper()
	for range 100 {
		p := fmt.Sprint(20000 + rand.IntN(10000))
		if l, err := net.Listen("tcp", "127.0.0.1:"+p); err == nil {
			l.Close()
			return p
		}
	}
	t.Fatal("no free port")
	return ""
}

func (c *chapter) swapPorts(s string) string {
	for book, used := range c.ports {
		s = regexp.MustCompile(`\b`+book+`\b`).ReplaceAllString(s, used)
	}
	return s
}

func (c *chapter) restorePorts(s string) string {
	for book, used := range c.ports {
		s = regexp.MustCompile(`\b`+used+`\b`).ReplaceAllString(s, book)
	}
	return s
}

var (
	hideLine = regexp.MustCompile(`(?m)^.*(?://|--|#)hide[ \t]*(?:\n|\z)`)
	hideMark = regexp.MustCompile(`(?m)[ \t]*(?://|--|#)hide[ \t]*$`)
)

func visible(body string) string  { return hideLine.ReplaceAllString(body, "") }
func runnable(body string) string { return hideMark.ReplaceAllString(body, "") }

// ---- Go examples ----

// opening is what a fragment finds already open. The examples need not be
// durable, so they skip the fsyncs.
var opening = map[string]string{
	"eng": `e, err := bytdb.Open("shed.db", bytdb.WithSyncNever())
	check(err)
	defer e.Close()
`,
	"sql": `e, err := bytdb.Open("shed.db", bytdb.WithSyncNever())
	check(err)
	defer e.Close()
	db := bsql.New(e)
	_ = db
`,
	"std": `db, err := sql.Open("bytdb", "shed.db?sync=never")
	check(err)
	defer db.Close()
	_ = db
`,
	"none": "",
}

// importable lists the packages a fragment may use without importing them.
// The key is the name in the code, which for bytdb's sql package is the alias
// the book gives it.
var importable = map[string]string{
	"bytes": "bytes", "context": "context", "errors": "errors", "fmt": "fmt", "http": "net/http", "io": "io",
	"net": "net", "os": "os", "runtime": "runtime", "signal": "os/signal", "slices": "slices", "sql": "database/sql",
	"strings": "strings", "sync": "sync", "syscall": "syscall", "time": "time",
	"bsql":      "github.com/rohanthewiz/bytdb/sql",
	"bytdb":     "github.com/rohanthewiz/bytdb",
	"pgwire":    "github.com/rohanthewiz/bytdb/pgwire",
	"pgx":       "github.com/jackc/pgx/v5",
	"replicate": "github.com/rohanthewiz/bytdb/replicate",
	"s3":        "github.com/rohanthewiz/bytdb/replicate/s3",
	"stdlib":    "github.com/rohanthewiz/bytdb/stdlib",
	"tuple":     "github.com/rohanthewiz/bytdb/tuple",
}

// program turns a block into a complete source file.
func (c *chapter) program(b block) string {
	body := c.swapPorts(runnable(b.body))
	if b.has("run") {
		return body
	}
	pre := opening[b.opt("frag", b.opt("check", ""))]

	// Declarations that start in column 0 cannot stay inside main. Each runs
	// to its closing brace in column 0, or ends on its own line.
	var decls, rest, cur []string
	for line := range strings.Lines(body) {
		switch {
		case len(cur) > 0:
			cur = append(cur, line)
		case strings.HasPrefix(line, "func ") || strings.HasPrefix(line, "type "):
			cur = []string{line}
		default:
			rest = append(rest, line)
			continue
		}
		if strings.HasPrefix(line, "}") || len(cur) == 1 && strings.HasSuffix(strings.TrimSpace(line), "}") {
			decls = append(decls, strings.Join(cur, ""))
			cur = nil
		}
	}

	code := pre + strings.Join(rest, "") + strings.Join(decls, "\n")
	var imports strings.Builder
	// Sorted, because the build cache works by content: in map order every run
	// would compile every example again.
	for _, name := range slices.Sorted(maps.Keys(importable)) {
		// Qualified and exported, and not the tail of a longer name or path.
		if regexp.MustCompile(`(?:^|[^\w."/])` + name + `\.[A-Z]`).MatchString(code) {
			fmt.Fprintf(&imports, "\t%s %q\n", name, importable[name])
		}
	}
	if strings.Contains(code, `sql.Open("bytdb"`) && !strings.Contains(code, "stdlib.") {
		imports.WriteString("\t_ \"github.com/rohanthewiz/bytdb/stdlib\"\n") // the driver
	}
	return "package main\n\nimport (\n\tlog \"log\"\n" + imports.String() + ")\n\n" +
		"func check(err error) {\n\tif err != nil {\n\t\tlog.SetFlags(0)\n\t\tlog.Fatal(err)\n\t}\n}\n\n" +
		strings.Join(decls, "\n") + "\nfunc main() {\n" + pre + strings.Join(rest, "") + "\n}\n"
}

func pkgName(c *chapter, i int) string {
	return fmt.Sprintf("ex_%s_%d", strings.ReplaceAll(c.name, "-", "_"), i)
}

// compileGo builds the shell, the server and all Go examples in a throwaway
// module and returns its directory. The examples become packages behind one
// dispatching main: about 60 separate programs would spend minutes linking.
func compileGo(t *testing.T, chs []*chapter) string {
	t.Helper()
	dir := realTempDir(t)
	for _, f := range []string{"go.mod", "go.sum"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	goTool := func(args ...string) {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", args[0], err, out)
		}
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	// go.mod's replaces are relative to this directory.
	goTool("mod", "edit", "-module=bookrun",
		"-replace=github.com/rohanthewiz/bytdb="+root,
		"-replace=github.com/rohanthewiz/bytdb/pgwire="+filepath.Join(root, "pgwire"))

	var imports, cases strings.Builder
	for _, c := range chs {
		for i, b := range c.blocks {
			if !b.isProgram() {
				continue
			}
			pkg := pkgName(c, i)
			code := strings.Replace(c.program(b), "package main", "package "+pkg, 1)
			code = strings.Replace(code, "func main()", "func Main()", 1)
			if err := os.Mkdir(filepath.Join(dir, pkg), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, pkg, "main.go"), []byte(code), 0o644); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&imports, "\t\"bookrun/%s\"\n", pkg)
			fmt.Fprintf(&cases, "\tcase %q:\n\t\t%s.Main()\n", pkg, pkg)
		}
	}
	main := "package main\n\nimport (\n\t\"os\"\n" + imports.String() + ")\n\nfunc main() {\n\tswitch os.Args[1] {\n" +
		cases.String() + "\tdefault:\n\t\tpanic(\"no such example\")\n\t}\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	// -trimpath keeps this directory's name, new on every run, out of the
	// build cache's keys. Without it every run compiles every example afresh.
	goTool("build", "-trimpath", "-o", "bin/", ".",
		"github.com/rohanthewiz/bytdb/pgwire/cmd/bytdb", "github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd")
	t.Logf("compiled the examples in %v", time.Since(start).Round(time.Millisecond))
	return dir
}

// ---- running a chapter ----

// realTempDir resolves symlinks (macOS's /var), so that the directory can be
// found, and removed, in the examples' output.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

type runner struct {
	t       *testing.T
	c       *chapter
	dir     string // the chapter's working directory
	modDir  string // from compileGo
	env     []string
	servers []int // process groups with something left in the background
}

func newRunner(t *testing.T, c *chapter, modDir, path string, goEnv []string) *runner {
	r := &runner{t: t, c: c, dir: realTempDir(t), modDir: modDir}
	helperFile := filepath.Join(modDir, "helpers-"+c.name+".sh")
	if err := os.WriteFile(helperFile, []byte(helpers), 0o644); err != nil {
		t.Fatal(err)
	}
	sample, err := filepath.Abs(filepath.Join(outDir, "toolshed.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// A HOME of its own keeps the developer's settings (.psqlrc, shell
	// history) out of the output; the Go caches are then named explicitly.
	r.env = append(os.Environ(),
		"PATH="+filepath.Join(modDir, "bin")+string(os.PathListSeparator)+path,
		"HOME="+r.dir, "BASH_ENV="+helperFile, "SHED="+sample, "GOMODDIR="+modDir, "GOWORK=off",
		"PGCONNECT_TIMEOUT=5", "GOMEMLIMIT=off", "TZ=UTC")
	r.env = append(r.env, goEnv...)
	t.Cleanup(func() {
		for _, pgid := range r.servers {
			syscall.Kill(-pgid, syscall.SIGKILL) // only what a failed chapter left behind
		}
	})
	return r
}

// bin names a program that compileGo built. The full path matters: exec looks
// in this process's PATH, not in the one the chapter gets.
func (r *runner) bin(name string) string { return filepath.Join(r.modDir, "bin", name) }

// run executes a command in the chapter's directory and returns its output.
// merged interleaves stderr with stdout; otherwise stderr follows.
func (r *runner) run(stdin string, merged bool, name string, args ...string) (string, error) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), exampleTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = r.dir, r.env, strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if merged {
		cmd.Stderr = &stdout
	}
	// Its own process group, so that a timeout, or the cleanup, reaches the
	// servers that a shell block starts in the background.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		r.t.Fatalf("timed out: %s %s\n%s", name, strings.Join(args, " "), stdin)
	}
	// An example may fail, and several do on purpose. Not starting at all is
	// a fault of this test, and callers that ignore err must not hide it.
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		r.t.Fatalf("%s: %v", name, err)
	}
	if cmd.Process != nil && syscall.Kill(-cmd.Process.Pid, 0) == nil {
		r.servers = append(r.servers, cmd.Process.Pid)
	}
	return stdout.String() + stderr.String(), err
}

var (
	manyBlank = regexp.MustCompile(`\n{3,}`)
	trailing  = regexp.MustCompile(`(?m)[ \t]+$`)
	trouble   = regexp.MustCompile(`(?i)error|panic|fatal|gave up`)
)

// clean removes what differs from one run to the next.
func (r *runner) clean(out string) string {
	out = r.c.restorePorts(out)
	out = strings.ReplaceAll(out, r.dir+"/", "")
	out = strings.ReplaceAll(out, r.dir, ".")
	out = manyBlank.ReplaceAllString(out, "\n\n")
	return trailing.ReplaceAllString(strings.Trim(out, "\n"), "")
}

// render runs the chapter's examples in order and returns the finished page.
func (r *runner) render() string {
	t, c := r.t, r.c
	if c.seeded {
		if out, err := r.run("", true, "bash", "-c", `bytdb -sync never shed.db < "$SHED"`); err != nil {
			t.Fatalf("loading the sample database: %v\n%s", err, out)
		}
	}
	var page strings.Builder
	fmt.Fprintf(&page, "<!-- Generated from book/src/%s.md, which is the file to edit; then: cd book && go test -update -->\n\n", c.name)
	last := 0
	for i, b := range c.blocks {
		page.WriteString(c.text[last:b.start])
		last = b.end
		page.WriteString(r.example(i, b))
		if b.has("hidden") || b.has("refused") { // leaves no gap behind
			for last < len(c.text) && c.text[last] == '\n' {
				last++
			}
		}
	}
	page.WriteString(c.text[last:])
	return page.String()
}

// example runs one block and returns the Markdown that replaces it.
func (r *runner) example(i int, b block) string {
	t, c := r.t, r.c
	line := 1 + strings.Count(c.text[:b.start], "\n")
	if c.seeded {
		line++ // the seed comment, cut off on loading
	}
	where := fmt.Sprintf("%s/%s.md:%d", srcDir, c.name, line)

	shown, out := visible(b.body), ""
	var err error
	switch {
	case b.lang == "go" && b.has("file"):
		code, ferr := format.Source([]byte(b.body))
		if ferr != nil {
			t.Fatalf("%s: %v", where, ferr)
		}
		app := filepath.Join(r.dir, "app")
		if err := errors.Join(os.MkdirAll(app, 0o755),
			os.WriteFile(filepath.Join(app, b.opts["file"]), []byte(c.swapPorts(string(code))), 0o644)); err != nil {
			t.Fatal(err)
		}
		shown = string(code)

	case b.isProgram():
		if code, ferr := format.Source([]byte(shown)); ferr == nil {
			shown = string(code)
		}
		if b.has("check") {
			break // compiled with the others; there is nothing to run
		}
		out, err = r.run("", false, r.bin("bookrun"), pkgName(c, i))
		if err != nil {
			t.Errorf("%s: %v\n%s", where, err, out)
		}

	case b.lang == "sql" && b.has("refused"):
		// One statement a line, each on its own, so that one being accepted
		// cannot hide behind the next one's error.
		for stmt := range strings.Lines(b.body) {
			out, err := r.run("", true, r.bin("bytdb"), "shed.db", stmt)
			switch {
			case err == nil:
				t.Errorf("%s: bytdb now accepts %s%s", where, stmt, out)
			case strings.Contains(out, "relation ") && strings.Contains(out, "does not exist"):
				// Refused for a missing table, which says nothing about the syntax.
				t.Errorf("%s: %s%s", where, stmt, out)
			}
		}
		return ""

	case b.lang == "sql" && b.has("run"):
		// No check of the exit status: many examples show an error.
		out, _ = r.run(runnable(b.body), true, r.bin("bytdb"),
			"-sync", "never", "-"+b.opt("mode", "box"), "-cmd", ".changes on", b.opt("db", "shed.db"))

	case b.lang == "sh" && b.has("run"):
		out, _ = r.run("", true, "bash", "-c", c.swapPorts(runnable(b.body)))

	case len(b.opts) > 0:
		t.Fatalf("%s: unknown annotation on a %s block", where, b.lang)

	default:
		return c.text[b.start:b.end]
	}

	out = r.clean(out)
	switch {
	case b.has("hidden"):
		if out != "" {
			t.Errorf("%s: a hidden block must print nothing, got:\n%s", where, out)
		}
		return ""
	case b.has("quiet"):
		if trouble.MatchString(out) {
			t.Errorf("%s: a quiet block failed:\n%s", where, out)
		}
		out = ""
	}
	md := "```" + b.lang + "\n" + strings.TrimRight(shown, " \t\n") + "\n```"
	if out != "" {
		md += "\n\n```text\n" + out + "\n```"
	}
	return md
}

// ---- the test ----

func TestBook(t *testing.T) {
	chs := loadChapters(t)

	// A page without a source would never be checked again.
	pages, err := filepath.Glob(filepath.Join(outDir, "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pages {
		name := strings.TrimSuffix(filepath.Base(p), ".md")
		if !slices.ContainsFunc(chs, func(c *chapter) bool { return c.name == name }) {
			t.Errorf("%s has no source in %s", p, srcDir)
		}
	}

	// Homebrew's libpq has psql but stays off the PATH.
	path := strings.Join([]string{os.Getenv("PATH"), "/opt/homebrew/opt/libpq/bin", "/usr/local/opt/libpq/bin"},
		string(os.PathListSeparator))
	t.Setenv("PATH", path)

	raw, err := exec.Command("go", "env", "GOMODCACHE", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	caches := strings.Fields(string(raw))
	goEnv := []string{"GOMODCACHE=" + caches[0], "GOCACHE=" + caches[1]}

	modDir := compileGo(t, chs)
	for _, c := range chs {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, tool := range []string{"psql", "curl", "openssl"} {
				if _, err := exec.LookPath(tool); err != nil && c.uses(tool) {
					if os.Getenv("CI") != "" { // where a skip would go unseen
						t.Fatalf("this chapter needs %s", tool)
					}
					t.Skipf("this chapter needs %s", tool)
				}
			}
			got := newRunner(t, c, modDir, path, goEnv).render()
			page := filepath.Join(outDir, c.name+".md")
			if *update {
				if t.Failed() {
					t.Fatalf("%s left as it was", page)
				}
				if err := os.WriteFile(page, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(page)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("%s is out of date.\n%s\nIf the new output is right, run: cd book && go test -update",
					page, firstDifference(string(want), got))
			}
		})
	}
}

// firstDifference shows where two pages part, with the lines that lead there.
func firstDifference(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	i := 0
	for i < len(w) && i < len(g) && w[i] == g[i] {
		i++
	}
	part := func(lines []string) string {
		return strings.Join(lines[min(i, len(lines)):min(i+8, len(lines))], "\n")
	}
	return fmt.Sprintf("From line %d, after:\n%s\n--- published\n%s\n--- now\n%s",
		i+1, strings.Join(w[max(0, i-6):i], "\n"), part(w), part(g))
}
