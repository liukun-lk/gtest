package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module example.com/m\n\ngo 1.26\n"
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseArgsFlagsAfterPackages(t *testing.T) {
	o, err := parseArgs([]string{"-race", "./a", "-run", "X", "./b", "--", "-test.v"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.race || o.run != "X" || strings.Join(o.pkgs, " ") != "./a ./b" || strings.Join(o.args, " ") != "-test.v" {
		t.Fatalf("got %+v", o)
	}
	if _, err := parseArgs([]string{"-coverpkg", "./..."}); err == nil {
		t.Fatal("-coverpkg without -coverprofile must fail")
	}
}

func TestRunBuildsOnceRunsInPackageDirAndMergesCoverage(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir()) // os.UserCacheDir on darwin
	dir := writeModule(t, map[string]string{
		// two packages with the same base name must not share a binary
		"a/util/u.go":      "package util\n\nfunc One() int { return 1 }\n",
		"a/util/u_test.go": "package util\n\nimport (\"os\"; \"testing\")\n\nfunc TestOne(t *testing.T) {\n\tif _, err := os.Stat(\"u.go\"); err != nil { t.Fatal(\"not run in package dir\") }\n\tif One() != 1 { t.Fatal() }\n}\n",
		"b/util/u.go":      "package util\n\nfunc Two() int { return 2 }\n",
		"b/util/u_test.go": "package util\n\nimport \"testing\"\n\nfunc TestTwo(t *testing.T) { if Two() != 2 { t.Fatal() } }\n",
	})
	cov := filepath.Join(t.TempDir(), "c.out")
	o, err := parseArgs([]string{"-C", dir, "-n", "2", "-coverpkg", "./...", "-coverprofile", cov, "./..."})
	if err != nil {
		t.Fatal(err)
	}
	if rc := run(o); rc != 0 {
		t.Fatalf("rc=%d", rc)
	}
	data, err := os.ReadFile(cov)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "mode:"); got != 1 {
		t.Fatalf("merged profile has %d mode lines", got)
	}
	for _, f := range []string{"a/util/u.go", "b/util/u.go"} {
		if !strings.Contains(string(data), f) {
			t.Fatalf("profile misses %s", f)
		}
	}

	// A second run must reuse the binaries. go touches an up-to-date output, so compare the
	// inode: a link writes a new file.
	pkgs, _ := listTestPackages(o)
	cache, unlock, _ := cacheDir(o)
	unlock()
	if err := build(o, cache, pkgs); err != nil {
		t.Fatal(err)
	}
	if pkgs[0].Bin == pkgs[1].Bin {
		t.Fatalf("both packages share %s", pkgs[0].Bin)
	}
	before := map[string]uint64{}
	for _, p := range pkgs {
		st, err := os.Stat(p.Bin)
		if err != nil {
			t.Fatal(err)
		}
		before[p.ImportPath] = st.Sys().(*syscall.Stat_t).Ino
	}
	if rc := run(o); rc != 0 {
		t.Fatalf("second rc=%d", rc)
	}
	for _, p := range pkgs {
		st, _ := os.Stat(p.Bin)
		if st.Sys().(*syscall.Stat_t).Ino != before[p.ImportPath] {
			t.Fatalf("%s was relinked", p.ImportPath)
		}
	}
}

func TestRunReportsFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeModule(t, map[string]string{
		"f/f_test.go": "package f\n\nimport \"testing\"\n\nfunc TestFail(t *testing.T) { t.Fatal(\"boom\") }\n",
	})
	o, err := parseArgs([]string{"-C", dir, "-n", "3", "./..."})
	if err != nil {
		t.Fatal(err)
	}
	if rc := run(o); rc != 1 {
		t.Fatalf("rc=%d, want 1", rc)
	}
}

func TestFastPathSeesEdits(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc F() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { if F() != 1 { t.Fatal(\"F changed\") } }\n",
	})
	o, err := parseArgs([]string{"-C", dir, "./..."})
	if err != nil {
		t.Fatal(err)
	}
	if rc := run(o); rc != 0 {
		t.Fatalf("first rc=%d", rc)
	}
	cache, unlock, _ := cacheDir(o)
	unlock()
	if loadFast(o, cache, fingerprint(o)) == nil {
		t.Fatal("unchanged module must take the fast path")
	}
	if err := os.WriteFile(filepath.Join(dir, "p/p.go"), []byte("package p\n\nfunc F() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if loadFast(o, cache, fingerprint(o)) != nil {
		t.Fatal("an edited file must miss the fast path")
	}
	if rc := run(o); rc != 1 {
		t.Fatalf("edited F must fail the test, rc=%d", rc)
	}
}

func TestRaceEnv(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "GORACE=atexit_sleep_ms=0"},
		{"GORACE=halt_on_error=1", "GORACE=halt_on_error=1 atexit_sleep_ms=0"},
		{"GORACE=atexit_sleep_ms=500", "GORACE=atexit_sleep_ms=500"},
	}
	for _, c := range cases {
		env := []string{"A=1"}
		if c.in != "" {
			env = append(env, c.in)
		}
		got := raceEnv(env)
		if got[len(got)-1] != c.want {
			t.Errorf("%q: got %q", c.in, got)
		}
	}
}

func TestHasLocalReplace(t *testing.T) {
	if !hasLocalReplace([]byte("replace a => ../a\n")) || hasLocalReplace([]byte("replace a => b v1.0.0\n")) {
		t.Fatal("local replace detection")
	}
}

func TestPruneRemovesOrphansAndOwnDirsOnly(t *testing.T) {
	root := t.TempDir()
	mk := func(name, owner string) string {
		d := filepath.Join(root, name)
		os.MkdirAll(d, 0o755)
		if owner != "" {
			os.WriteFile(filepath.Join(d, ownerFile), []byte(owner+"\n"), 0o644)
		}
		return d
	}
	live, mine := t.TempDir(), t.TempDir()
	keep := mk("keep", live)
	gone := mk("gone", filepath.Join(root, "no-such-worktree"))
	legacy := mk("legacy", "")
	own := mk("own", mine)
	prune(root, mine, false)
	for d, want := range map[string]bool{keep: true, gone: false, legacy: false, own: true} {
		if _, err := os.Stat(d); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", filepath.Base(d), err == nil, want)
		}
	}
	prune(root, mine, true)
	if _, err := os.Stat(own); err == nil {
		t.Error("-clean must remove the module's own cache")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error("-clean must keep other live worktrees' caches")
	}
}

func TestProcsCapsConcurrentBinaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	marks := t.TempDir()
	// Each copy holds a lock file for 300 ms and fails if another copy holds one too.
	dir := writeModule(t, map[string]string{
		"q/q_test.go": "package q\n\nimport (\"os\"; \"path/filepath\"; \"testing\"; \"time\")\n\nfunc TestOne(t *testing.T) {\n\tf := filepath.Join(os.Getenv(\"MARKS\"), \"busy\")\n\tif err := os.Mkdir(f, 0o755); err != nil { t.Fatal(\"two copies ran at once\") }\n\ttime.Sleep(300 * time.Millisecond)\n\tos.Remove(f)\n}\n",
	})
	t.Setenv("MARKS", marks)
	o, err := parseArgs([]string{"-C", dir, "-n", "3", "-p", "1", "./..."})
	if err != nil {
		t.Fatal(err)
	}
	if rc := run(o); rc != 0 {
		t.Fatalf("-p 1 must run copies one at a time, rc=%d", rc)
	}
	o.procs = 3
	if rc := run(o); rc != 1 {
		t.Fatalf("-p 3 must run copies together (the test detects overlap), rc=%d", rc)
	}
}
