package sandbox

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const copyBufferSize = 256 * 1024 // 256 KiB TAR streaming buffer (Spike-001).

// CopyToContainerTransport streams a clean TAR archive (excluding every .git
// entry, blocking escaping symlinks/junctions, normalizing POSIX paths, and
// stripping special mode bits) into /workspace via CopyToContainer (ADR-002).
type CopyToContainerTransport struct{}

// NewCopyToContainerTransport constructs a CopyToContainerTransport.
func NewCopyToContainerTransport() *CopyToContainerTransport {
	return &CopyToContainerTransport{}
}

// PrepareContainer is a no-op for CopyToContainerTransport.
func (t *CopyToContainerTransport) PrepareContainer(
	_ context.Context,
	_ string,
	_ *container.Config,
	_ *container.HostConfig,
) (func() error, error) {
	return nil, nil
}

// PopulateWorkspace streams sourceDir into /workspace using a 256 KiB-buffered
// io.Pipe TAR stream and initializes the clean container-local git baseline.
func (t *CopyToContainerTransport) PopulateWorkspace(
	ctx context.Context,
	api DockerAPI,
	containerID string,
	sourceDir string,
	execFn execFunc,
) error {
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)

	go func() {
		err := streamCleanTar(ctx, sourceDir, pw)
		_ = pw.CloseWithError(err)
		errCh <- err
	}()

	_, copyErr := api.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: WorkspaceMountPath,
		Content:         pr,
	})
	_ = pr.CloseWithError(copyErr)
	tarErr := <-errCh

	// Never let io.ErrClosedPipe (caused by closing pr after early CopyToContainer
	// failure) mask the underlying copyErr.
	if tarErr != nil && !errors.Is(tarErr, io.ErrClosedPipe) && (copyErr == nil || !errors.Is(tarErr, copyErr)) {
		return fmt.Errorf("stream workspace tar: %w", tarErr)
	}
	if copyErr != nil {
		return fmt.Errorf("copy workspace to container: %w", copyErr)
	}

	return initContainerGitBaseline(ctx, execFn)
}

func streamCleanTar(ctx context.Context, sourceDir string, dst io.Writer) error {
	realRoot, err := resolveRealRoot(sourceDir)
	if err != nil {
		return err
	}

	bw := bufio.NewWriterSize(dst, copyBufferSize)
	tw := tar.NewWriter(bw)

	walkErr := filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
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

		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", relSlash, err)
		}

		mode := info.Mode()
		var linkTarget string
		switch {
		case mode&os.ModeSymlink != 0:
			linkTarget, err = os.Readlink(p)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", relSlash, err)
			}
			if err := validateSymlinkTarget(realRoot, p, linkTarget); err != nil {
				return err
			}
			linkTarget = filepath.ToSlash(linkTarget)

		case mode&os.ModeIrregular != 0:
			if target, err := os.Readlink(p); err == nil {
				return fmt.Errorf("%w: reparse point %q -> %q is forbidden", ErrSymlinkEscape, relSlash, target)
			}
			return nil

		case !mode.IsRegular() && !info.IsDir():
			// Skip special files (FIFOs, sockets, device nodes).
			return nil
		}

		hdr, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return fmt.Errorf("tar header %s: %w", relSlash, err)
		}
		hdr.Name = relSlash
		if info.IsDir() {
			hdr.Name += "/"
		}
		// Strip setuid, setgid, and sticky bits for defense-in-depth.
		hdr.Mode &^= 0o7000
		hdr.Uid = 0
		hdr.Gid = 0
		hdr.Uname = ""
		hdr.Gname = ""

		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("write tar header %s: %w", relSlash, err)
		}

		if mode.IsRegular() {
			//nolint:gosec // G304: p is walked under validated realRoot with symlinks checked.
			f, err := os.Open(p)
			if err != nil {
				return fmt.Errorf("open %s: %w", relSlash, err)
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("write tar body %s: %w", relSlash, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close %s: %w", relSlash, closeErr)
			}
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar writer: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush tar buffer: %w", err)
	}
	return nil
}
