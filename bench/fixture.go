package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// generate writes the fixture module: three service packages (svc/a, svc/b, svc/c) that share
// svc/core and link a generated dependency tree, so each test binary is as expensive to link
// as a real service's. The heavy functions are registered at init so the linker keeps them.
func generate(dir string, pkgs, funcs int) error {
	files := map[string]string{
		"go.mod":                     "module benchfx\n\ngo 1.26\n",
		"heavy/registry/registry.go": "package registry\n\nvar Funcs []func(int) int\n\nfunc Add(fs ...func(int) int) { Funcs = append(Funcs, fs...) }\n",
		"svc/core/core.go":           coreSrc,
	}
	var all strings.Builder
	all.WriteString("// Package all links every generated package.\npackage all\n\nimport (\n")
	for p := 0; p < pkgs; p++ {
		name := fmt.Sprintf("p%04d", p)
		fmt.Fprintf(&all, "\t_ \"benchfx/heavy/%s\"\n", name)
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\nimport \"benchfx/heavy/registry\"\n\n", name)
		for f := 0; f < funcs; f++ {
			// Distinct constants keep the bodies from being deduplicated.
			fmt.Fprintf(&b, "func f%d(x int) int {\n\ts := x ^ %d\n\tfor i := 0; i < %d; i++ {\n\t\ts = s*31 + i%%%d\n\t}\n\tif s > %d {\n\t\treturn s - %d\n\t}\n\treturn s\n}\n\n",
				f, p*funcs+f, f%7+1, f%5+2, f*13, p)
		}
		b.WriteString("func init() {\n\tregistry.Add(")
		for f := 0; f < funcs; f++ {
			fmt.Fprintf(&b, "f%d, ", f)
		}
		b.WriteString(")\n}\n")
		files["heavy/"+name+"/"+name+".go"] = b.String()
	}
	all.WriteString(")\n")
	files["heavy/all/all.go"] = all.String()
	for _, svc := range []string{"a", "b", "c"} {
		files["svc/"+svc+"/"+svc+".go"] = strings.ReplaceAll(svcSrc, "PKG", svc)
		files["svc/"+svc+"/"+svc+"_test.go"] = strings.ReplaceAll(svcTestSrc, "PKG", svc)
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

const coreSrc = `// Package core is shared by every service package: editing it relinks all of them.
package core

import (
	"sync"

	_ "benchfx/heavy/all"
)

// Counter is safe for concurrent use.
type Counter struct {
	mu sync.Mutex
	n  int
}

func (c *Counter) Add(d int) {
	c.mu.Lock()
	c.n += d
	c.mu.Unlock()
}

func (c *Counter) Value() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
`

const svcSrc = `package PKG

import "benchfx/svc/core"

// Sum adds xs into a counter from one goroutine per element.
func Sum(xs []int) int {
	var c core.Counter
	done := make(chan struct{})
	for _, x := range xs {
		go func() { c.Add(x); done <- struct{}{} }()
	}
	for range xs {
		<-done
	}
	return c.Value()
}
`

const svcTestSrc = `package PKG

import "testing"

func TestSum(t *testing.T) {
	if got := Sum([]int{1, 2, 3, 4}); got != 10 {
		t.Fatalf("Sum = %d, want 10", got)
	}
}

func TestConcurrent(t *testing.T) {
	xs := make([]int, 200)
	for i := range xs {
		xs[i] = i
	}
	if got := Sum(xs); got != 199*200/2 {
		t.Fatalf("Sum = %d", got)
	}
}
`
