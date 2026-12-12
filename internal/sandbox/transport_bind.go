package sandbox

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// BindMountTransport stages a clean copy of the host working tree (excluding
// every .git entry and rejecting escaping symlinks/junctions) into an ephemeral
// staging directory and bind-mounts it to /workspace with Config.User aligned
// to the worker uid:gid (ADR-002).
type BindMountTransport struct {
	stagingBaseDir string
	userFunc       func() string
}

// NewBindMountTransport constructs a BindMountTransport.
func NewBindMountTransport(stagingBaseDir string, userFunc func() string) *BindMountTransport {
	if userFunc == nil {
		userFunc = defaultBindUser
	}
	return &BindMountTransport{
		stagingBaseDir: stagingBaseDir,
		userFunc:       userFunc,
	}
}

func defaultBindUser() string {
	uid := os.Getuid()
	gid := os.Getgid()
	if uid < 0 || gid < 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", uid, gid)
}

// PrepareContainer copies sourceDir into an ephemeral staging directory,
// configures the /workspace bind mount, and sets Config.User.
func (t *BindMountTransport) PrepareContainer(
	ctx context.Context,
	sourceDir string,
	cfg *container.Config,
	hostCfg *container.HostConfig,
) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stagingDir, err := os.MkdirTemp(t.stagingBaseDir, "graft-stage-*")
	if err != nil {
		return nil, fmt.Errorf("create bind staging dir: %w", err)
	}
	cleanup := func() error {
		return removeAllWritable(stagingDir)
	}

	if err := copyCleanTree(ctx, sourceDir, stagingDir); err != nil {
		_ = cleanup()
		return nil, err
	}

	hostCfg.Mounts = append(hostCfg.Mounts, mount.Mount{
		Type:   mount.TypeBind,
		Source: stagingDir,
		Target: WorkspaceMountPath,
	})
	if user := t.userFunc(); user != "" {
		cfg.User = user
	}

	return cleanup, nil
}

// PopulateWorkspace initializes the clean container-local git baseline inside
// the bind-mounted /workspace.
func (t *BindMountTransport) PopulateWorkspace(
	ctx context.Context,
	_ DockerAPI,
	_ string,
	_ string,
	execFn execFunc,
) error {
	return initContainerGitBaseline(ctx, execFn)
}

// removeAllWritable removes dir, falling back to making directories/files
// owner-writable (skipping symlinks) if read-only entries prevent removal on
// Linux non-root workers.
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
			//nolint:nilerr // Best-effort chmod walk before retrying os.RemoveAll; symlinks and reparse points are skipped.
			return nil
		}
		if d.IsDir() {
			//nolint:gosec // G302,G122: directories inside ephemeral 0700 staging dir require 0700 to traverse and remove children.
			_ = os.Chmod(p, 0o700)
		} else {
			//nolint:gosec // G122: p is inside an ephemeral 0700 staging dir and symlinks are skipped via os.Lstat.
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func copyCleanTree(ctx context.Context, sourceDir, dstDir string) error {
	realRoot, err := resolveRealRoot(sourceDir)
	if err != nil {
		return err
	}

	return filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		rel, err := filepath.Rel(realRoot, p)
		if err != nil {
			return fmt.Errorf("relative path: %w", err)
		}
		if rel == "." {
			return nil
		}

		relSlash := filepath.ToSlash(rel)
		if isDotGitPath(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		dstPath := filepath.Join(dstDir, rel)
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", relSlash, err)
		}

		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", relSlash, err)
			}
			if err := validateSymlinkTarget(realRoot, p, target); err != nil {
				return err
			}
			//nolint:gosec // G122: symlink target is validated within realRoot and dstPath is in an ephemeral 0700 staging dir.
			return os.Symlink(target, dstPath)

		case mode&os.ModeIrregular != 0:
			// On Windows, NTFS directory junctions report ModeIrregular; probe
			// os.Readlink and fail closed if it is a reparse point (T-05).
			if target, err := os.Readlink(p); err == nil {
				return fmt.Errorf("%w: reparse point %q -> %q is forbidden", ErrSymlinkEscape, relSlash, target)
			}
			return nil

		case d.IsDir():
			// Ensure owner rwx (0700) so non-root workers can populate and remove
			// directories even when source dirs are 0555.
			perm := (mode.Perm() &^ 0o7000) | 0o700
			return os.MkdirAll(dstPath, perm)

		case mode.IsRegular():
			return copyRegularFile(p, dstPath, mode.Perm()&^0o7000)

		default:
			// Skip special files (FIFOs, sockets, device nodes).
			return nil
		}
	})
}

func copyRegularFile(src, dst string, perm fs.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	//nolint:gosec // G304: src is walked under validated realRoot with symlinks checked.
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	//nolint:gosec // G304: dst is inside an ephemeral 0700 staging directory.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dst, err)
	}
	return nil
}
