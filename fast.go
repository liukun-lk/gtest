package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The fast path skips `go list` and `go test -c` (1-6 s on a large module even when nothing
// changed) when a fingerprint of everything that can change a test binary matches the one
// taken before the last build.
//
// shortcut: the fingerprint is path, size and mtime of every file in the module, not content,
// and ignores files outside the module except go.mod's toolchain, the go binary and the go env
// file. A local `replace` or a go.work disables it. Upgrade to content hashes if a tool that
// rewrites files with the same size and mtime shows up.

type manifest struct {
	Fingerprint string
	Pkgs        []*pkg
}

func manifestPath(o *options, cache string) string {
	h := sha256.Sum256([]byte(strings.Join(o.pkgs, "\x00") + "\x00" + o.tags))
	return filepath.Join(cache, "manifest-"+hex.EncodeToString(h[:6])+".json")
}

// loadFast returns the packages of the last build when nothing changed since, else nil.
func loadFast(o *options, cache, fp string) []*pkg {
	if fp == "" {
		return nil
	}
	data, err := os.ReadFile(manifestPath(o, cache))
	if err != nil {
		return nil
	}
	var m manifest
	if json.Unmarshal(data, &m) != nil || m.Fingerprint != fp || len(m.Pkgs) == 0 {
		return nil
	}
	for _, p := range m.Pkgs {
		if _, err := os.Stat(p.Bin); err != nil {
			return nil
		}
	}
	return m.Pkgs
}

func saveFast(o *options, cache, fp string, pkgs []*pkg) {
	if fp == "" {
		return
	}
	data, _ := json.Marshal(manifest{Fingerprint: fp, Pkgs: pkgs})
	tmp := manifestPath(o, cache) + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		os.Rename(tmp, manifestPath(o, cache))
	}
}

func moduleRoot(dir string) (string, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no go.mod above %s", dir)
		}
		d = parent
	}
}

// buildEnv lists the environment that changes what `go test -c` produces.
var buildEnv = []string{"GOFLAGS", "GOOS", "GOARCH", "GOAMD64", "GOARM64", "GOEXPERIMENT", "GOTOOLCHAIN",
	"GOPATH", "GOMODCACHE", "GOROOT", "CGO_ENABLED", "CC", "CXX", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS", "PATH"}

// fingerprint returns "" when the fast path cannot be trusted for this module.
func fingerprint(o *options) string {
	// GTEST_NO_FASTPATH lets the benchmark measure the fast path's share.
	if os.Getenv("GOWORK") != "" || os.Getenv("GTEST_NO_FASTPATH") != "" {
		return ""
	}
	root, err := moduleRoot(o.dir)
	if err != nil {
		return ""
	}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || hasLocalReplace(gomod) {
		return ""
	}
	for d := filepath.Dir(root); ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil {
			return ""
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", root, strings.Join(o.buildFlags(), " "))
	for _, k := range buildEnv {
		fmt.Fprintf(h, "%s=%s\x00", k, os.Getenv(k))
	}
	stamp := func(p string) {
		if st, err := os.Stat(p); err == nil {
			fmt.Fprintf(h, "%s %d %d\x00", p, st.Size(), st.ModTime().UnixNano())
		}
	}
	if goBin, err := exec.LookPath("go"); err == nil {
		real, _ := filepath.EvalSymlinks(goBin)
		stamp(real)
	}
	if cfg, err := os.UserConfigDir(); err == nil {
		stamp(filepath.Join(cfg, "go", "env"))
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		// go ignores directories starting with . or _ (and .dev-loop / .git change every run).
		if d.IsDir() && p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %d %d\x00", p[len(root):], info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hasLocalReplace(gomod []byte) bool {
	for _, line := range bytes.Split(gomod, []byte("\n")) {
		if _, target, ok := bytes.Cut(line, []byte("=>")); ok {
			t := bytes.TrimSpace(target)
			if bytes.HasPrefix(t, []byte(".")) || bytes.HasPrefix(t, []byte("/")) {
				return true
			}
		}
	}
	return false
}
