// Command gtest runs Go tests without relinking unchanged test binaries.
//
// `go test` links every package's test binary into a temporary directory on each call, and
// never caches the link: on a module with a large dependency graph that link costs 10-20 s per
// package even when nothing changed (only a cached *result* is free, and -count=1 or a new
// -run defeats that). gtest builds each test binary with `go test -c -o <stable path>`, which
// skips the link while the binary is up to date, then runs the binaries itself in each
// package's directory, all packages in parallel. -n N runs N copies of every binary side by
// side for stress runs and stops at the first failure.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"syscall"
	"time"
)

type options struct {
	dir      string
	race     bool
	tags     string
	ldflags  string
	coverpkg string
	coverOut string
	run      string
	skip     string
	count    int
	copies   int
	procs    int
	cpu      string
	timeout  time.Duration
	verbose  bool
	keep     int
	cpuprof  string
	clean    bool
	debug    bool
	last     time.Time
	args     []string // passed to the test binary as is
	pkgs     []string
}

func parseArgs(argv []string) (*options, error) {
	o := &options{}
	fs := flag.NewFlagSet("gtest", flag.ContinueOnError)
	fs.StringVar(&o.dir, "C", ".", "module directory to run in")
	fs.BoolVar(&o.race, "race", false, "build with the race detector")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.StringVar(&o.ldflags, "ldflags", "-w", "linker flags (-w skips DWARF and halves the link; race reports keep file:line)")
	fs.StringVar(&o.coverpkg, "coverpkg", "", "packages to instrument for coverage (needs -coverprofile)")
	fs.StringVar(&o.coverOut, "coverprofile", "", "write a merged coverage profile here")
	fs.StringVar(&o.run, "run", "", "run only tests matching this regexp")
	fs.StringVar(&o.skip, "skip", "", "skip tests matching this regexp")
	fs.IntVar(&o.count, "count", 1, "run each test this many times in each copy")
	fs.IntVar(&o.copies, "n", 1, "run this many copies of each test binary in parallel; the first failure stops the rest")
	fs.IntVar(&o.procs, "p", runtime.NumCPU(), "test binaries to run at once (like go test -p)")
	fs.StringVar(&o.cpu, "cpu", "", "GOMAXPROCS list passed as -test.cpu")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "per test binary timeout")
	fs.BoolVar(&o.verbose, "v", false, "verbose test output")
	fs.IntVar(&o.keep, "tail", 60, "lines of a failing binary's output to print")
	fs.StringVar(&o.cpuprof, "cpuprofile", "", "write gtest's own CPU profile here")
	fs.BoolVar(&o.debug, "debug", false, "print per-phase timings")
	fs.BoolVar(&o.clean, "clean", false, "remove this module directory's cached test binaries and exit")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gtest [flags] <packages> [-- test binary args]")
		fs.PrintDefaults()
	}
	rest := argv
	if i := indexOf(argv, "--"); i >= 0 {
		rest, o.args = argv[:i], argv[i+1:]
	}
	// Go's flag package stops at the first positional argument; allow flags after packages too.
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		o.pkgs = append(o.pkgs, rest[0])
		rest = rest[1:]
	}
	if len(o.pkgs) == 0 {
		o.pkgs = []string{"."}
	}
	if o.coverpkg != "" && o.coverOut == "" {
		return nil, errors.New("-coverpkg needs -coverprofile")
	}
	if o.count < 1 || o.copies < 1 || o.procs < 1 {
		return nil, errors.New("-count, -n and -p must be at least 1")
	}
	return o, nil
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// buildFlags are the flags that change the binary, so they key the cache directory.
func (o *options) buildFlags() []string {
	f := []string{"-ldflags=" + o.ldflags}
	if o.race {
		f = append(f, "-race")
	}
	if o.tags != "" {
		f = append(f, "-tags="+o.tags)
	}
	if o.coverpkg != "" {
		f = append(f, "-coverpkg="+o.coverpkg)
	} else if o.coverOut != "" {
		f = append(f, "-cover")
	}
	return f
}

// testArgs translates gtest flags to the test binary's -test.* flags for one copy.
func (o *options) testArgs(profile string) []string {
	a := []string{"-test.paniconexit0", "-test.timeout=" + o.timeout.String(), fmt.Sprintf("-test.count=%d", o.count)}
	if o.run != "" {
		a = append(a, "-test.run="+o.run)
	}
	if o.skip != "" {
		a = append(a, "-test.skip="+o.skip)
	}
	if o.cpu != "" {
		a = append(a, "-test.cpu="+o.cpu)
	}
	if o.verbose {
		a = append(a, "-test.v=true")
	}
	if profile != "" {
		a = append(a, "-test.coverprofile="+profile)
	}
	return append(a, o.args...)
}

type pkg struct {
	ImportPath, Dir, Bin string
}

func main() {
	o, err := parseArgs(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "gtest:", err)
		os.Exit(2)
	}
	if o.clean {
		os.Exit(clean(o))
	}
	if o.cpuprof != "" {
		f, err := os.Create(o.cpuprof)
		if err != nil {
			fmt.Fprintln(os.Stderr, "gtest:", err)
			os.Exit(2)
		}
		pprof.StartCPUProfile(f)
		rc := run(o)
		pprof.StopCPUProfile()
		f.Close()
		os.Exit(rc)
	}
	os.Exit(run(o))
}

// phase prints the time since the previous phase when -debug is set.
func (o *options) phase(name string) {
	if o.debug {
		now := time.Now()
		fmt.Fprintf(os.Stderr, "gtest: %-8s %6.3fs\n", name, now.Sub(o.last).Seconds())
		o.last = now
	}
}

func run(o *options) int {
	start := time.Now()
	o.last = start
	cache, unlock, err := cacheDir(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gtest:", err)
		return 2
	}
	o.phase("lock")
	// Taken before the build: a file saved during the build must invalidate the next run.
	fp := fingerprint(o)
	o.phase("stamp")
	pkgs := loadFast(o, cache, fp)
	if pkgs == nil {
		if pkgs, err = listTestPackages(o); err != nil {
			unlock()
			fmt.Fprintln(os.Stderr, "gtest:", err)
			return 2
		}
		o.phase("list")
		if len(pkgs) == 0 {
			unlock()
			fmt.Println("gtest: no packages with tests")
			return 0
		}
		if err := build(o, cache, pkgs); err != nil {
			unlock()
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		saveFast(o, cache, fp, pkgs)
	}
	built := time.Since(start)
	o.phase("build")
	// Running holds the lock too: a concurrent build would replace a binary that is executing.
	rc := runAll(o, cache, pkgs)
	unlock()
	o.phase("run")
	fmt.Printf("gtest: build %.1fs, run %.1fs\n", built.Seconds(), (time.Since(start) - built).Seconds())
	return rc
}

func listTestPackages(o *options) ([]*pkg, error) {
	args := append([]string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}\t{{.Dir}}{{end}}"}, o.pkgs...)
	if o.tags != "" {
		args = append(args[:1], append([]string{"-tags=" + o.tags}, args[1:]...)...)
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = o.dir
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var ps []*pkg
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if ip, dir, ok := strings.Cut(line, "\t"); ok {
			ps = append(ps, &pkg{ImportPath: ip, Dir: dir})
		}
	}
	return ps, nil
}

// cacheDir returns a directory keyed by module directory and build flags, locked for this process.
func cacheDir(o *options) (string, func(), error) {
	abs, err := filepath.Abs(o.dir)
	if err != nil {
		return "", nil, err
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", nil, err
	}
	h := sha256.Sum256([]byte(abs + "\x00" + strings.Join(o.buildFlags(), "\x00")))
	root := filepath.Join(base, "dl-gtest")
	prune(root, abs, false)
	dir := filepath.Join(root, hex.EncodeToString(h[:6]))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, ownerFile), []byte(abs+"\n"), 0o644); err != nil {
		return "", nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return "", nil, err
	}
	return dir, func() { f.Close() }, nil
}

// rounds splits packages so that no two in one round share a base name: `go test -c -o dir/`
// names each binary <base>.test and refuses duplicates.
func rounds(pkgs []*pkg) [][]*pkg {
	var rs [][]*pkg
	seen := map[string]int{}
	for _, p := range pkgs {
		base := filepath.Base(p.ImportPath)
		r := seen[base]
		seen[base]++
		if r == len(rs) {
			rs = append(rs, nil)
		}
		rs[r] = append(rs[r], p)
	}
	return rs
}

// build links each package's test binary to a stable path. `go test -c -o` skips the link while
// the binary is up to date, which is where the time goes. All packages of a round go through
// one go invocation: separate invocations would each compile the same changed dependencies.
func build(o *options, cache string, pkgs []*pkg) error {
	for i, r := range rounds(pkgs) {
		dir := filepath.Join(cache, fmt.Sprintf("r%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		args := append([]string{"test", "-c", "-o", dir + string(filepath.Separator)}, o.buildFlags()...)
		for _, p := range r {
			p.Bin = filepath.Join(dir, filepath.Base(p.ImportPath)+".test")
			args = append(args, p.ImportPath)
		}
		cmd := exec.Command("go", args...)
		cmd.Dir = o.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("FAIL [build failed]\n%s", out)
		}
	}
	return nil
}

type result struct {
	pkg     *pkg
	copy    int
	dur     time.Duration
	out     []byte
	err     error
	stopped bool // killed because another copy of the same package failed first
}

func runAll(o *options, cache string, pkgs []*pkg) int {
	results := make([][]*result, len(pkgs))
	sem := make(chan struct{}, o.procs)
	var wg sync.WaitGroup
	for i, p := range pkgs {
		ctx, cancel := context.WithCancel(context.Background())
		results[i] = make([]*result, o.copies)
		for c := 0; c < o.copies; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				r := runOne(ctx, o, cache, p, c)
				if r.err != nil && ctx.Err() == nil {
					cancel()
				} else if r.err != nil {
					r.stopped = true
				}
				results[i][c] = r
			}()
		}
		defer cancel()
	}
	wg.Wait()

	rc := 0
	var profiles []string
	for _, rs := range results {
		if fail := firstFailure(rs); fail != nil {
			rc = 1
			fmt.Printf("--- output of %s (copy %d of %d) ---\n%s", fail.pkg.ImportPath, fail.copy+1, o.copies, tail(fail.out, o.keep))
			fmt.Printf("FAIL\t%s\t%.1fs\t%v\n", fail.pkg.ImportPath, fail.dur.Seconds(), fail.err)
			continue
		}
		var longest time.Duration
		for _, r := range rs {
			longest = max(longest, r.dur)
			if o.verbose {
				os.Stdout.Write(r.out)
			}
			if p := profilePath(cache, r.pkg, r.copy); o.coverOut != "" {
				profiles = append(profiles, p)
			}
		}
		fmt.Printf("ok\t%s\t%.1fs\n", rs[0].pkg.ImportPath, longest.Seconds())
	}
	if o.coverOut != "" && rc == 0 {
		if err := mergeProfiles(profiles, o.coverOut); err != nil {
			fmt.Fprintln(os.Stderr, "gtest: coverage:", err)
			return 1
		}
	}
	return rc
}

func firstFailure(rs []*result) *result {
	var stopped *result
	for _, r := range rs {
		if r.err != nil && !r.stopped {
			return r
		}
		if r.err != nil && stopped == nil {
			stopped = r
		}
	}
	return stopped
}

func profilePath(cache string, p *pkg, copy int) string {
	// next to the binary: packages with one base name build in different round directories.
	return fmt.Sprintf("%s.%d.cov", strings.TrimSuffix(p.Bin, ".test"), copy)
}

func runOne(ctx context.Context, o *options, cache string, p *pkg, copy int) *result {
	profile := ""
	if o.coverOut != "" {
		profile = profilePath(cache, p, copy)
		os.Remove(profile)
	}
	cmd := exec.CommandContext(ctx, p.Bin, o.testArgs(profile)...)
	cmd.Dir = p.Dir
	cmd.Env = raceEnv(os.Environ())
	start := time.Now()
	out, err := cmd.CombinedOutput()
	return &result{pkg: p, copy: copy, dur: time.Since(start), out: out, err: err}
}

// mergeProfiles concatenates profiles under one mode line; go tool cover sums repeated blocks.
func mergeProfiles(paths []string, dst string) error {
	var b strings.Builder
	for i, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		head, body, _ := strings.Cut(string(data), "\n")
		if i == 0 {
			b.WriteString(head + "\n")
		}
		b.WriteString(body)
	}
	return os.WriteFile(dst, []byte(b.String()), 0o644)
}

func tail(out []byte, n int) string {
	lines := strings.SplitAfter(string(out), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "")
}

// raceEnv turns off ThreadSanitizer's exit sleep (atexit_sleep_ms, default 1000): every race
// test process otherwise waits 1 s before exiting. A race inside a test still fails it; only
// a race in a goroutine still running after the last test can go unreported.
func raceEnv(env []string) []string {
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GORACE="); ok {
			if !strings.Contains(v, "atexit_sleep_ms") {
				env[i] = strings.TrimSpace(kv + " atexit_sleep_ms=0")
			}
			return env
		}
	}
	return append(env, "GORACE=atexit_sleep_ms=0")
}

func clean(o *options) int {
	abs, err := filepath.Abs(o.dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gtest:", err)
		return 2
	}
	base, err := os.UserCacheDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gtest:", err)
		return 2
	}
	for _, d := range prune(filepath.Join(base, "dl-gtest"), abs, true) {
		fmt.Println("removed", d)
	}
	return 0
}
