// Command bench compares gtest with go test on the loops a developer or an agent runs most.
//
// By default it generates a fixture module whose three test packages link a large dependency
// tree, so every link is expensive like a real service. -mod runs the same scenarios on an
// existing module instead. Each scenario runs -runs times, alternating the tools, and reports
// the median. A second table attributes gtest's gain on an unchanged rerun to its parts.
//
//	go run ./bench
//	go run ./bench -pkgs 800 -funcs 400 -runs 5
//	go run ./bench -mod ~/src/svc -test-pkgs ./svc/a,./svc/b -touch-test svc/a/a_test.go \
//	    -touch-src svc/core/core.go -stress-pkg ./svc/a -stress-run TestConcurrent
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// restores undo file edits; cleanups also remove the work directory. Both run on exit,
// also on SIGINT / SIGTERM, so -mod never leaves an edited file in the user's module.
var (
	mu                 sync.Mutex
	restores, cleanups []func()
)

func onCleanup(list *[]func(), f func()) {
	mu.Lock()
	*list = append(*list, f)
	mu.Unlock()
}

func main() {
	pkgs := flag.Int("pkgs", 400, "generated dependency packages linked into every test binary")
	funcs := flag.Int("funcs", 400, "functions per generated package")
	runs := flag.Int("runs", 3, "runs per scenario and tool; the median is reported")
	mod := flag.String("mod", "", "existing module to benchmark instead of the fixture")
	testPkgs := flag.String("test-pkgs", "./svc/a,./svc/b,./svc/c", "comma-separated packages under test")
	touchTest := flag.String("touch-test", "svc/a/a_test.go", "test file to edit (relative to the module)")
	touchSrc := flag.String("touch-src", "svc/core/core.go", "production file every package under test imports")
	stressPkg := flag.String("stress-pkg", "./svc/a", "package for the stress scenario")
	stressRun := flag.String("stress-run", "TestConcurrent", "test for the stress scenario")
	stressCount := flag.Int("stress-count", 20, "total runs in the stress scenario")
	race := flag.Bool("race", true, "build with -race")
	keep := flag.Bool("keep", false, "keep the work directory")
	flag.Parse()
	if *runs < 1 {
		check(fmt.Errorf("-runs must be at least 1"))
	}
	defer runCleanups()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		runCleanups()
		os.Exit(130)
	}()

	work, err := os.MkdirTemp("", "gtest-bench-")
	check(err)
	if !*keep {
		onCleanup(&cleanups, func() { os.RemoveAll(work) })
	} else {
		fmt.Fprintln(os.Stderr, "work dir:", work)
	}
	gtest := filepath.Join(work, "gtest")
	repo, err := os.Getwd()
	check(err)
	run(repo, nil, "go", "build", "-o", gtest, ".")

	dir := *mod
	if dir == "" {
		dir = filepath.Join(work, "fx")
		fmt.Fprintf(os.Stderr, "generating fixture (%d x %d)...\n", *pkgs, *funcs)
		check(generate(dir, *pkgs, *funcs))
	} else if dir, err = filepath.Abs(dir); err != nil {
		check(err)
	}
	tp := strings.Split(*testPkgs, ",")
	rf := []string{}
	if *race {
		rf = append(rf, "-race")
	}
	goTest := func(extra ...string) []string {
		return append(append(append([]string{"go", "test"}, rf...), extra...), tp...)
	}
	gt := func(extra ...string) []string { return append(append(append([]string{gtest}, rf...), extra...), tp...) }

	fmt.Fprintln(os.Stderr, "warming the build cache...")
	run(dir, nil, goTest("-count=1")...)
	run(dir, nil, gt()...)
	size := binarySize(dir, work, tp[0], rf)

	edits := 0
	edit := func(rel string) func() {
		path := filepath.Join(dir, rel)
		orig, err := os.ReadFile(path)
		check(err)
		restore := func() { os.WriteFile(path, orig, 0o644) }
		onCleanup(&restores, restore)
		return func() {
			edits++
			// A new function changes the package's export data, so every dependent relinks.
			body := append(append([]byte{}, orig...), fmt.Sprintf("\nfunc ZzBench%d() int { return %d }\n", edits, edits)...)
			check(os.WriteFile(path, body, 0o644))
		}
	}
	editTest, editSrc := edit(*touchTest), edit(*touchSrc)

	type scenario struct {
		name   string
		before func() // runs untimed before each timed run
		goCmd  []string
		gtCmd  []string
		filter bool // append a run-unique -run pattern, as an edit-test loop does
	}
	n := max(1, *stressCount/runtime.NumCPU())
	copies := (*stressCount + n - 1) / n
	stressGo := append(append(append([]string{"go", "test"}, rf...), fmt.Sprintf("-count=%d", *stressCount), "-run", *stressRun), *stressPkg)
	stressGt := append(append(append([]string{gtest}, rf...), "-n", fmt.Sprint(copies), "-count", fmt.Sprint(n), "-run", *stressRun), *stressPkg)
	scenarios := []scenario{
		{"rerun, nothing changed (`-count=1`)", nil, goTest("-count=1"), gt(), false},
		{"rerun with a new `-run` filter", nil, goTest(), gt(), true},
		{"after editing one package's test file", editTest, goTest("-count=1"), gt(), false},
		{"after editing code every package imports", editSrc, goTest("-count=1"), gt(), false},
		{fmt.Sprintf("stress: one test x%d", *stressCount), nil, stressGo, stressGt, false},
	}
	var rows [][]string
	for _, s := range scenarios {
		var gd, td []time.Duration
		for i := 0; i < *runs; i++ {
			if s.before != nil {
				s.before()
			}
			goCmd, gtCmd := s.goCmd, s.gtCmd
			if s.filter {
				// A pattern this run has not used: go test's result cache cannot answer it.
				f := []string{"-run", fmt.Sprintf("Test|NoSuchTest%d", time.Now().UnixNano())}
				goCmd = append(append(goCmd[:2:2], f...), goCmd[2:]...)
				gtCmd = append(append(gtCmd[:1:1], f...), gtCmd[1:]...)
			}
			gd = append(gd, timed(dir, nil, goCmd...))
			if s.before != nil {
				s.before()
			}
			td = append(td, timed(dir, nil, gtCmd...))
		}
		g, t := median(gd), median(td)
		rows = append(rows, []string{s.name, secs(g), secs(t), fmt.Sprintf("%.1fx", g.Seconds()/t.Seconds())})
		fmt.Fprintf(os.Stderr, "  %s: go test %s, gtest %s\n", s.name, secs(g), secs(t))
	}
	mu.Lock()
	runAll(restores)
	restores = nil
	mu.Unlock()
	run(dir, nil, gt()...) // back to the unedited binaries

	// Attribution on the unchanged rerun: switch gtest's optimizations off one at a time.
	type variant struct {
		name string
		env  []string
		cmd  []string
	}
	variants := []variant{
		{"`go test -count=1` (relinks every package)", nil, goTest("-count=1")},
		{"gtest, binary reuse only", []string{"GTEST_NO_FASTPATH=1", "GORACE=atexit_sleep_ms=1000"}, gt()},
		{"+ skip `go list` / `go test -c` when nothing changed", []string{"GORACE=atexit_sleep_ms=1000"}, gt()},
	}
	if *race {
		variants = append(variants, variant{"+ no race exit sleep (all of gtest)", nil, gt()})
	}
	var arows [][]string
	for _, v := range variants {
		var ds []time.Duration
		for i := 0; i < *runs; i++ {
			ds = append(ds, timed(dir, v.env, v.cmd...))
		}
		arows = append(arows, []string{v.name, secs(median(ds))})
	}

	fmt.Printf("\n%s/%s, %d CPUs, %s, load %s; test binary %.0f MB; median of %d runs\n\n",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), goVersion(), loadavg(), size, *runs)
	table([]string{"Scenario", "go test", "gtest", "Speedup"}, rows)
	fmt.Println()
	table([]string{"Unchanged rerun", "Time"}, arows)
}

func goVersion() string {
	out, _ := exec.Command("go", "env", "GOVERSION").Output()
	return strings.TrimSpace(string(out))
}

func loadavg() string {
	out, err := exec.Command("uptime").Output()
	if err != nil {
		return "?"
	}
	s := string(out)
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return strings.TrimSpace(s[i+2:])
	}
	return strings.TrimSpace(s)
}

func binarySize(dir, work, pkg string, flags []string) float64 {
	bin := filepath.Join(work, "size.test")
	run(dir, nil, append(append([]string{"go", "test", "-c", "-o", bin}, flags...), pkg)...)
	st, err := os.Stat(bin)
	check(err)
	return float64(st.Size()) / 1e6
}

func timed(dir string, env []string, args ...string) time.Duration {
	start := time.Now()
	run(dir, env, args...)
	return time.Since(start)
}

func run(dir string, env []string, args ...string) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		check(fmt.Errorf("%s: %v\n%s", strings.Join(args, " "), err, out))
	}
}

func median(ds []time.Duration) time.Duration {
	s := append([]time.Duration{}, ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

func secs(d time.Duration) string { return fmt.Sprintf("%.2f s", d.Seconds()) }

func table(head []string, rows [][]string) {
	fmt.Println("| " + strings.Join(head, " | ") + " |")
	fmt.Println("|" + strings.Repeat("-|", len(head)))
	for _, r := range rows {
		fmt.Println("| " + strings.Join(r, " | ") + " |")
	}
}

// runCleanups runs each cleanup once, whichever of exit, check or a signal comes first.
func runCleanups() {
	mu.Lock()
	defer mu.Unlock()
	runAll(restores)
	runAll(cleanups)
	restores, cleanups = nil, nil
}

func runAll(fs []func()) {
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

func check(err error) {
	if err != nil {
		runCleanups()
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}
