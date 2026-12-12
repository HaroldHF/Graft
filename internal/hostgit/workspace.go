package hostgit

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// Workspace represents an ephemeral host-side Git checkout with physical
// separation between its .git directory and its working tree.
type Workspace struct {
	rootDir  string
	gitDir   string
	workTree string
	homeDir  string
	repoURL  string

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// WorkTreePath returns the host path to the clean working tree (which contains
// zero .git files or directories).
func (w *Workspace) WorkTreePath() string {
	if w == nil {
		return ""
	}
	return w.workTree
}

// GitDirPath returns the host path to the physically separated Git metadata
// directory.
func (w *Workspace) GitDirPath() string {
	if w == nil {
		return ""
	}
	return w.gitDir
}

// RepoURL returns the validated repository URL used to clone this workspace.
func (w *Workspace) RepoURL() string {
	if w == nil {
		return ""
	}
	return w.repoURL
}

// Close removes the entire job workspace root directory (gitdir, worktree, and
// isolated home). Close is idempotent; concurrent callers wait for teardown to
// complete and observe the same error.
func (w *Workspace) Close() error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		if w.rootDir == "" {
			return
		}
		if err := removeAllWritable(w.rootDir); err != nil {
			w.closeErr = fmt.Errorf("remove workspace %s: %w", w.rootDir, err)
		}
	})
	return w.closeErr
}

// removeAllWritable removes dir, falling back to making directories/files
// owner-writable (skipping symlinks and reparse points via os.Lstat) if
// read-only files such as .git/objects/* prevent removal on Windows/Linux.
func removeAllWritable(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			//nolint:nilerr // Best-effort chmod walk before retrying os.RemoveAll.
			return nil
		}
		info, lstatErr := os.Lstat(p)
		if lstatErr != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			//nolint:nilerr // Best-effort chmod walk; skip symlinks and reparse points.
			return nil
		}
		if d.IsDir() {
			//nolint:gosec // G302,G122: directories inside ephemeral workspace root require 0700 to traverse and remove children.
			_ = os.Chmod(p, 0o700)
		} else {
			//nolint:gosec // G122: p is inside ephemeral workspace root and symlinks/reparse points are skipped via os.Lstat.
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func (w *Workspace) isClosed() bool {
	if w == nil {
		return true
	}
	return w.closed.Load()
}
