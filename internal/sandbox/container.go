package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

const (
	execInspectPollStart = 10 * time.Millisecond
	execInspectPollMax   = 50 * time.Millisecond
)

type containerSandbox struct {
	id             string
	api            DockerAPI
	cleanupTimeout time.Duration
	stagingCleanup func() error

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func (s *containerSandbox) ID() string {
	return s.id
}

func (s *containerSandbox) isClosed() bool {
	return s.closed.Load()
}

func (s *containerSandbox) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	res, _, err := s.execInternal(ctx, req)
	return res, err
}

func (s *containerSandbox) execInternal(ctx context.Context, req ExecRequest) (ExecResult, bool, error) {
	if ctx == nil {
		return ExecResult{}, false, fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if len(req.Cmd) == 0 {
		return ExecResult{}, false, fmt.Errorf("%w: cmd is required", ErrInvalidInput)
	}
	if s.isClosed() {
		return ExecResult{}, false, ErrSandboxClosed
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultExecTimeout
	}
	maxOutput := req.MaxOutputBytes
	if maxOutput <= 0 {
		maxOutput = DefaultMaxOutputBytes
	}
	workDir := req.WorkDir
	if workDir == "" {
		workDir = WorkspaceMountPath
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	created, err := s.api.ExecCreate(execCtx, s.id, client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		TTY:          false,
		WorkingDir:   workDir,
		Cmd:          req.Cmd,
	})
	if err != nil {
		if execCtx.Err() != nil {
			closeErr := s.Close(ctx)
			return ExecResult{}, false, errors.Join(wrapExecCancelErr(execCtx.Err()), closeErr)
		}
		return ExecResult{}, false, fmt.Errorf("exec create: %w", err)
	}

	hijacked, err := s.api.ExecAttach(execCtx, created.ID, client.ExecAttachOptions{TTY: false})
	if err != nil {
		if execCtx.Err() != nil {
			closeErr := s.Close(ctx)
			return ExecResult{}, false, errors.Join(wrapExecCancelErr(execCtx.Err()), closeErr)
		}
		return ExecResult{}, false, fmt.Errorf("exec attach: %w", err)
	}

	var closeHijackOnce sync.Once
	closeHijack := func() {
		closeHijackOnce.Do(func() {
			hijacked.Close()
		})
	}
	defer closeHijack()

	stopClose := context.AfterFunc(execCtx, closeHijack)

	stdoutBuf := &limitedBuffer{limit: maxOutput}
	stderrBuf := &limitedBuffer{limit: maxOutput}
	_, copyErr := stdcopy.StdCopy(stdoutBuf, stderrBuf, hijacked.Reader)
	stopClose()
	closeHijack()

	// If the timeout or parent context expired during execution, immediately
	// tear down the container because closing the attach stream does not kill
	// in-container processes (ADR-002).
	if execErr := execCtx.Err(); execErr != nil {
		closeErr := s.Close(ctx)
		return ExecResult{
			Stdout:    stdoutBuf.Bytes(),
			Stderr:    stderrBuf.Bytes(),
			Truncated: stdoutBuf.truncated || stderrBuf.truncated,
		}, stdoutBuf.truncated, errors.Join(wrapExecCancelErr(execErr), closeErr)
	}
	if copyErr != nil {
		return ExecResult{}, stdoutBuf.truncated, fmt.Errorf("read exec output: %w", copyErr)
	}

	// Poll ExecInspect until Running == false to avoid Docker's EOF-before-exit
	// race returning a false ExitCode: 0.
	backoff := execInspectPollStart
	var inspect client.ExecInspectResult
	for {
		inspect, err = s.api.ExecInspect(execCtx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			if execErr := execCtx.Err(); execErr != nil {
				closeErr := s.Close(ctx)
				return ExecResult{}, stdoutBuf.truncated, errors.Join(wrapExecCancelErr(execErr), closeErr)
			}
			return ExecResult{}, stdoutBuf.truncated, fmt.Errorf("exec inspect: %w", err)
		}
		if !inspect.Running {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-execCtx.Done():
			timer.Stop()
			closeErr := s.Close(ctx)
			return ExecResult{
				Stdout:    stdoutBuf.Bytes(),
				Stderr:    stderrBuf.Bytes(),
				Truncated: stdoutBuf.truncated || stderrBuf.truncated,
			}, stdoutBuf.truncated, errors.Join(wrapExecCancelErr(execCtx.Err()), closeErr)
		case <-timer.C:
		}
		if backoff < execInspectPollMax {
			backoff *= 2
			if backoff > execInspectPollMax {
				backoff = execInspectPollMax
			}
		}
	}

	return ExecResult{
		ExitCode:  inspect.ExitCode,
		Stdout:    stdoutBuf.Bytes(),
		Stderr:    stderrBuf.Bytes(),
		Truncated: stdoutBuf.truncated || stderrBuf.truncated,
	}, stdoutBuf.truncated, nil
}

func (s *containerSandbox) WriteFile(ctx context.Context, relPath string, content []byte) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isClosed() {
		return ErrSandboxClosed
	}
	if len(content) > MaxWriteFileBytes {
		return fmt.Errorf("%w: file content (%d bytes) exceeds %d byte limit", ErrInvalidInput, len(content), MaxWriteFileBytes)
	}
	cleanPath, err := validateWritePath(relPath)
	if err != nil {
		return err
	}

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)

	if dir := path.Dir(cleanPath); dir != "." {
		var cur strings.Builder
		for seg := range strings.SplitSeq(dir, "/") {
			if cur.Len() > 0 {
				cur.WriteByte('/')
			}
			cur.WriteString(seg)
			if err := tw.WriteHeader(&tar.Header{
				Name:     cur.String() + "/",
				Mode:     0o755,
				Typeflag: tar.TypeDir,
			}); err != nil {
				return fmt.Errorf("write tar dir header %q: %w", cur.String(), err)
			}
		}
	}

	if err := tw.WriteHeader(&tar.Header{
		Name:     cleanPath,
		Mode:     0o644,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		return fmt.Errorf("write tar file header %q: %w", cleanPath, err)
	}
	if len(content) > 0 {
		if _, err := tw.Write(content); err != nil {
			return fmt.Errorf("write tar file body %q: %w", cleanPath, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar archive for %q: %w", cleanPath, err)
	}

	_, err = s.api.CopyToContainer(ctx, s.id, client.CopyToContainerOptions{
		DestinationPath: WorkspaceMountPath,
		Content:         bytes.NewReader(archive.Bytes()),
	})
	if err != nil {
		return fmt.Errorf("copy file %q to sandbox: %w", cleanPath, err)
	}
	return nil
}

func validateWritePath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: write path must not be empty", ErrInvalidInput)
	}
	if hasControlChars(raw) {
		return "", fmt.Errorf("%w: write path contains control characters", ErrInvalidInput)
	}
	if isAbsoluteAnyOS(raw) {
		return "", fmt.Errorf("%w: write path %q must be relative", ErrInvalidInput, raw)
	}
	norm := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasSuffix(norm, "/") {
		return "", fmt.Errorf("%w: write path %q must not be a directory", ErrInvalidInput, raw)
	}
	for seg := range strings.SplitSeq(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: write path %q contains path traversal", ErrInvalidInput, raw)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: write path %q escapes workspace", ErrInvalidInput, raw)
	}
	if isDotGitPath(cleaned) {
		return "", fmt.Errorf("%w: write path %q targets restricted .git path", ErrInvalidInput, raw)
	}
	return cleaned, nil
}

func (s *containerSandbox) ExtractDiff(ctx context.Context, opts ...ExtractDiffOption) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if s.isClosed() {
		return nil, ErrSandboxClosed
	}

	var cfg extractDiffConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	baseGit := []string{
		"git",
		"-c", "safe.directory=/workspace",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.autocrlf=false",
		"-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false",
	}

	if cfg.includeUntracked {
		addCmd := append(append([]string{}, baseGit...), "add", "-N", "--", ".")
		res, err := s.Exec(ctx, ExecRequest{Cmd: addCmd, WorkDir: WorkspaceMountPath})
		if err != nil {
			return nil, fmt.Errorf("stage untracked files: %w", err)
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("stage untracked files (exit %d): %s", res.ExitCode, truncateStderr(res.Stderr))
		}
	} else if len(cfg.stagePaths) > 0 {
		for _, p := range cfg.stagePaths {
			if err := validateStagePath(p); err != nil {
				return nil, err
			}
		}
		addCmd := append(append([]string{}, baseGit...), "add", "-N", "--")
		addCmd = append(addCmd, cfg.stagePaths...)
		res, err := s.Exec(ctx, ExecRequest{Cmd: addCmd, WorkDir: WorkspaceMountPath})
		if err != nil {
			return nil, fmt.Errorf("stage paths: %w", err)
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("stage paths (exit %d): %s", res.ExitCode, truncateStderr(res.Stderr))
		}
	}

	diffCmd := append(append([]string{}, baseGit...),
		"-c", "diff.noprefix=false",
		"-c", "diff.mnemonicPrefix=false",
		"diff", "--no-ext-diff", "--no-textconv", "HEAD", "--",
	)
	res, stdoutTruncated, err := s.execInternal(ctx, ExecRequest{
		Cmd:            diffCmd,
		WorkDir:        WorkspaceMountPath,
		MaxOutputBytes: MaxDiffBytes + 1,
	})
	if err != nil {
		return nil, fmt.Errorf("extract diff: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("extract diff (exit %d): %s", res.ExitCode, truncateStderr(res.Stderr))
	}
	if stdoutTruncated || len(res.Stdout) > MaxDiffBytes {
		return nil, fmt.Errorf("%w: diff exceeds %d bytes", ErrDiffTooLarge, MaxDiffBytes)
	}
	return res.Stdout, nil
}

func validateStagePath(p string) error {
	if p == "" {
		return fmt.Errorf("%w: stage path must not be empty", ErrInvalidInput)
	}
	if hasControlChars(p) {
		return fmt.Errorf("%w: stage path contains control characters", ErrInvalidInput)
	}
	if strings.HasPrefix(p, ":") || strings.HasPrefix(p, "-") {
		return fmt.Errorf("%w: stage path %q has forbidden prefix", ErrInvalidInput, p)
	}
	if isAbsoluteAnyOS(p) {
		return fmt.Errorf("%w: stage path %q must be relative", ErrInvalidInput, p)
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: stage path %q contains path traversal", ErrInvalidInput, p)
		}
	}
	if isDotGitPath(norm) {
		return fmt.Errorf("%w: stage path %q targets restricted .git path", ErrInvalidInput, p)
	}
	return nil
}

// Close forcibly removes the container, its volumes, and any host staging
// directory. Close is idempotent; concurrent callers wait for teardown to
// complete and observe the same error.
func (s *containerSandbox) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if ctx == nil {
			ctx = context.Background()
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cleanupTimeout)
		defer cancel()

		var errs []error
		_, err := s.api.ContainerRemove(cleanupCtx, s.id, client.ContainerRemoveOptions{
			Force:         true,
			RemoveVolumes: true,
		})
		if err != nil && !errdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove container %s: %w", s.id, err))
		}
		if s.stagingCleanup != nil {
			if err := s.stagingCleanup(); err != nil {
				errs = append(errs, fmt.Errorf("remove staging dir: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func wrapExecCancelErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrExecTimeout, context.DeadlineExceeded)
	}
	return err
}

// limitedBuffer captures up to limit bytes and records whether additional
// bytes were discarded.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) <= remain {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remain])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}
