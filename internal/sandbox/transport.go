package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/moby/moby/api/types/container"
)

const (
	maxErrStderrPreview = 4096
	maxSymlinkHops      = 40
)

var gitShortAliasRe = regexp.MustCompile(`(?i)^git~[0-9]+$`)

type execFunc func(ctx context.Context, req ExecRequest) (ExecResult, error)

// WorkspaceTransport abstracts how a clean host working tree is provisioned
// into /workspace inside a sandbox container (ADR-002).
type WorkspaceTransport interface {
	// PrepareContainer configures container/host options (e.g. bind mounts and
	// Config.User) before ContainerCreate. The returned cleanup function is
	// always invoked on container teardown or Create rollback.
	PrepareContainer(ctx context.Context, sourceDir string, cfg *container.Config, hostCfg *container.HostConfig) (cleanup func() error, err error)

	// PopulateWorkspace populates /workspace after ContainerStart and
	// initializes the clean container-local git baseline.
	PopulateWorkspace(ctx context.Context, api DockerAPI, containerID string, sourceDir string, execFn execFunc) error
}

// isDotGitPath reports whether any path segment of a slash-normalized relative
// path is ".git" (case-insensitive, stripping trailing dots/spaces, and
// matching Windows 8.3 short aliases like GIT~1).
func isDotGitPath(relSlash string) bool {
	cleaned := path.Clean(strings.ReplaceAll(relSlash, `\`, "/"))
	for _, seg := range strings.Split(cleaned, "/") {
		trimmed := strings.TrimRight(seg, ". ")
		if strings.EqualFold(trimmed, ".git") || gitShortAliasRe.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func isAbsoluteAnyOS(target string) bool {
	if target == "" {
		return false
	}
	if filepath.IsAbs(target) || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) {
		return true
	}
	if len(target) >= 2 && target[1] == ':' {
		c := target[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	return false
}

// validateSymlinkTarget verifies that a symlink at linkPath pointing to target
// stays strictly inside realSourceRoot by resolving every path component in
// memory (bounded to maxSymlinkHops), expanding intermediate symlinks even when
// the final target does not exist on disk (defeating chained broken-symlink
// escapes, T-05).
func validateSymlinkTarget(realSourceRoot, linkPath, target string) error {
	root := filepath.Clean(realSourceRoot)
	_, err := resolveWithinRoot(root, filepath.Dir(linkPath), target, 0)
	return err
}

func resolveWithinRoot(root, baseDir, target string, hops int) (string, error) {
	if hops > maxSymlinkHops {
		return "", fmt.Errorf("%w: symlink resolution exceeded %d hops", ErrSymlinkEscape, maxSymlinkHops)
	}
	if isAbsoluteAnyOS(target) {
		return "", fmt.Errorf("%w: absolute symlink target %q is forbidden", ErrSymlinkEscape, target)
	}

	cur := filepath.Clean(baseDir)
	if !isWithinRoot(root, cur) {
		return "", fmt.Errorf("%w: base path escapes workspace", ErrSymlinkEscape)
	}

	norm := strings.ReplaceAll(target, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if cur == root {
				return "", fmt.Errorf("%w: %s", ErrSymlinkEscape, target)
			}
			cur = filepath.Dir(cur)
			if !isWithinRoot(root, cur) {
				return "", fmt.Errorf("%w: %s", ErrSymlinkEscape, target)
			}
		default:
			next := filepath.Join(cur, seg)
			info, err := os.Lstat(next)
			if err == nil {
				mode := info.Mode()
				if mode&os.ModeSymlink != 0 {
					subTarget, readErr := os.Readlink(next)
					if readErr != nil {
						return "", fmt.Errorf("%w: cannot read symlink %q", ErrSymlinkEscape, seg)
					}
					cur, err = resolveWithinRoot(root, cur, subTarget, hops+1)
					if err != nil {
						return "", err
					}
					continue
				}
				if mode&os.ModeIrregular != 0 {
					if _, readErr := os.Readlink(next); readErr == nil {
						return "", fmt.Errorf("%w: reparse point %q is forbidden", ErrSymlinkEscape, seg)
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: cannot stat %q", ErrSymlinkEscape, seg)
			}
			cur = next
		}
	}
	if !isWithinRoot(root, cur) {
		return "", fmt.Errorf("%w: %s", ErrSymlinkEscape, target)
	}
	return cur, nil
}

func isWithinRoot(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveRealRoot(sourceDir string) (string, error) {
	absSource, err := filepath.Abs(sourceDir)
	if err != nil {
		return "", fmt.Errorf("resolve source dir: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absSource)
	if err != nil {
		return "", fmt.Errorf("eval source dir symlinks: %w", err)
	}
	return filepath.Clean(realRoot), nil
}

func truncateStderr(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > maxErrStderrPreview {
		return s[:maxErrStderrPreview] + "... [truncated]"
	}
	return s
}

// initContainerGitBaseline initializes an isolated, container-local git
// repository inside /workspace so ExtractDiff can compute clean unified diffs
// against HEAD without ever exposing the host's .git directory (ADR-002).
func initContainerGitBaseline(ctx context.Context, execFn execFunc) error {
	steps := []struct {
		name string
		cmd  []string
	}{
		{
			name: "init",
			cmd:  []string{"git", "-c", "safe.directory=/workspace", "-c", "core.hooksPath=/dev/null", "-c", "core.autocrlf=false", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "init", "-q"},
		},
		{
			name: "add",
			cmd:  []string{"git", "-c", "safe.directory=/workspace", "-c", "core.hooksPath=/dev/null", "-c", "core.autocrlf=false", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "add", "-A"},
		},
		{
			name: "commit",
			cmd: []string{
				"git",
				"-c", "safe.directory=/workspace",
				"-c", "core.hooksPath=/dev/null",
				"-c", "core.autocrlf=false",
				"-c", "core.fsmonitor=false",
				"-c", "submodule.recurse=false",
				"-c", "user.name=Graft Sandbox",
				"-c", "user.email=sandbox@graft.local",
				"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "graft sandbox baseline",
			},
		},
	}

	for _, step := range steps {
		res, err := execFn(ctx, ExecRequest{
			Cmd:     step.cmd,
			WorkDir: WorkspaceMountPath,
		})
		if err != nil {
			return fmt.Errorf("init container git baseline (%s): %w", step.name, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("init container git baseline (%s) failed (exit %d): %s", step.name, res.ExitCode, truncateStderr(res.Stderr))
		}
	}
	return nil
}
