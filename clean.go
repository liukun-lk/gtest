package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Each cache directory records the module directory it serves in an "owner" file, so that a
// test binary cache (hundreds of MB a worktree) goes away with its worktree.

const ownerFile = "owner"

// prune removes cache directories whose owner directory no longer exists or, with all set,
// that belong to dir. A directory another gtest holds the lock on is left alone.
func prune(root, dir string, all bool) (removed []string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(root, e.Name())
		data, err := os.ReadFile(filepath.Join(d, ownerFile))
		owner := strings.TrimSpace(string(data))
		switch {
		case err != nil:
			// written before owner files existed; nothing can claim it
		case all && owner == dir:
		default:
			if _, err := os.Stat(owner); err == nil {
				continue
			}
		}
		if removeUnlocked(d) {
			removed = append(removed, d)
		}
	}
	return removed
}

func removeUnlocked(d string) bool {
	f, err := os.OpenFile(filepath.Join(d, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	return os.RemoveAll(d) == nil
}
