package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/HaroldHF/Graft/internal/config"
)

type mockDockerAPI struct {
	mu sync.Mutex

	createOpts  []client.ContainerCreateOptions
	startIDs    []string
	removeCalls []removeCall
	tarEntries  []tarEntry
	execCmds    [][]string
	execByID    map[string][]string
	inspectCnt  map[string]int

	createErr       error
	startErr        error
	copyErr         error
	copyFailFast    bool // fail CopyToContainer immediately without reading opts.Content
	removeErr       error
	execHandle      func(ctx context.Context, cmd []string) (stdout, stderr []byte, exitCode int, block bool)
	runningBeforeOK int // number of ExecInspect calls returning Running=true before Running=false
}

type removeCall struct {
	id   string
	opts client.ContainerRemoveOptions
}

type tarEntry struct {
	name string
	mode int64
	body []byte
}

func (m *mockDockerAPI) ContainerCreate(_ context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createOpts = append(m.createOpts, opts)
	if m.createErr != nil {
		return client.ContainerCreateResult{}, m.createErr
	}
	return client.ContainerCreateResult{ID: "ctr-test-123"}, nil
}

func (m *mockDockerAPI) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startIDs = append(m.startIDs, id)
	if m.startErr != nil {
		return client.ContainerStartResult{}, m.startErr
	}
	return client.ContainerStartResult{}, nil
}

func (m *mockDockerAPI) ContainerRemove(_ context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeCalls = append(m.removeCalls, removeCall{id: id, opts: opts})
	if m.removeErr != nil {
		return client.ContainerRemoveResult{}, m.removeErr
	}
	return client.ContainerRemoveResult{}, nil
}

func (m *mockDockerAPI) CopyToContainer(_ context.Context, _ string, opts client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	m.mu.Lock()
	failFast := m.copyFailFast
	copyErr := m.copyErr
	m.mu.Unlock()

	if failFast && copyErr != nil {
		return client.CopyToContainerResult{}, copyErr
	}

	var entries []tarEntry
	tr := tar.NewReader(opts.Content)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return client.CopyToContainerResult{}, err
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return client.CopyToContainerResult{}, err
		}
		entries = append(entries, tarEntry{name: hdr.Name, mode: hdr.Mode, body: body})
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.tarEntries = append(m.tarEntries, entries...)
	if m.copyErr != nil {
		return client.CopyToContainerResult{}, m.copyErr
	}
	return client.CopyToContainerResult{}, nil
}

func (m *mockDockerAPI) ExecCreate(_ context.Context, _ string, opts client.ExecCreateOptions) (client.ExecCreateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmdCopy := append([]string(nil), opts.Cmd...)
	m.execCmds = append(m.execCmds, cmdCopy)
	id := fmt.Sprintf("exec-%d", len(m.execCmds))
	if m.execByID == nil {
		m.execByID = make(map[string][]string)
	}
	m.execByID[id] = cmdCopy
	return client.ExecCreateResult{ID: id}, nil
}

func (m *mockDockerAPI) ExecAttach(ctx context.Context, execID string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	m.mu.Lock()
	cmd := m.execByID[execID]
	handler := m.execHandle
	m.mu.Unlock()

	var stdout, stderr []byte
	var block bool
	if handler != nil {
		stdout, stderr, _, block = handler(ctx, cmd)
	}

	serverConn, clientConn := net.Pipe()
	go func() {
		defer func() { _ = serverConn.Close() }()
		if len(stdout) > 0 {
			writeStdCopyFrame(serverConn, stdcopy.Stdout, stdout)
		}
		if len(stderr) > 0 {
			writeStdCopyFrame(serverConn, stdcopy.Stderr, stderr)
		}
		if block {
			<-ctx.Done()
		}
	}()

	return client.ExecAttachResult{
		HijackedResponse: client.HijackedResponse{
			Conn:   clientConn,
			Reader: bufio.NewReader(clientConn),
		},
	}, nil
}

func (m *mockDockerAPI) ExecInspect(ctx context.Context, execID string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	m.mu.Lock()
	cmd := m.execByID[execID]
	handler := m.execHandle
	if m.inspectCnt == nil {
		m.inspectCnt = make(map[string]int)
	}
	m.inspectCnt[execID]++
	cnt := m.inspectCnt[execID]
	runningBefore := m.runningBeforeOK
	m.mu.Unlock()

	if runningBefore > 0 && cnt <= runningBefore {
		return client.ExecInspectResult{Running: true, ExitCode: 0}, nil
	}

	exitCode := 0
	if handler != nil {
		_, _, exitCode, _ = handler(ctx, cmd)
	}
	return client.ExecInspectResult{Running: false, ExitCode: exitCode}, nil
}

func (m *mockDockerAPI) Close() error {
	return nil
}

func writeStdCopyFrame(w io.Writer, stream stdcopy.StdType, payload []byte) {
	hdr := [8]byte{
		byte(stream), 0, 0, 0,
		byte(len(payload) >> 24),
		byte(len(payload) >> 16),
		byte(len(payload) >> 8),
		byte(len(payload)),
	}
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(payload)
}

func defaultSandboxCfg() config.SandboxConfig {
	return config.SandboxConfig{
		CPUCores:   1.0,
		MemoryMB:   1024,
		PidsLimit:  256,
		MaxRetries: 3,
	}
}

func TestNewManagerValidationAndClose(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cfg           config.SandboxConfig
		wantErrSubstr string
	}{
		{
			name:          "NaN CPUCores rejected",
			cfg:           config.SandboxConfig{CPUCores: math.NaN(), MemoryMB: 1024, PidsLimit: 256},
			wantErrSubstr: "must be finite",
		},
		{
			name:          "Inf CPUCores rejected",
			cfg:           config.SandboxConfig{CPUCores: math.Inf(1), MemoryMB: 1024, PidsLimit: 256},
			wantErrSubstr: "must be finite",
		},
		{
			name:          "too small CPUCores rejected",
			cfg:           config.SandboxConfig{CPUCores: 0.001, MemoryMB: 1024, PidsLimit: 256},
			wantErrSubstr: "CPU cores must be between",
		},
		{
			name:          "too large MemoryMB rejected",
			cfg:           config.SandboxConfig{CPUCores: 1.0, MemoryMB: config.MaxSandboxMemoryMB + 1, PidsLimit: 256},
			wantErrSubstr: "memory_mb must be between",
		},
		{
			name:          "zero PidsLimit rejected",
			cfg:           config.SandboxConfig{CPUCores: 1.0, MemoryMB: 1024, PidsLimit: 0},
			wantErrSubstr: "pids_limit must be between",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewManager(tc.cfg, WithDockerClient(&mockDockerAPI{}))
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want ErrInvalidInput containing %q", err, tc.wantErrSubstr)
			}
		})
	}

	mock := &mockDockerAPI{removeErr: errdefs.ErrNotFound}
	mgr, err := NewManager(
		defaultSandboxCfg(),
		WithDockerClient(mock),
		WithCleanupTimeout(5*time.Second),
		WithStagingBaseDir(t.TempDir()),
	)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	if err := mgr.ForceRemove(context.Background(), "ctr-missing"); err != nil {
		t.Fatalf("ForceRemove(NotFound) failed: %v", err)
	}
	if err := mgr.ForceRemove(context.Background(), ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ForceRemove(empty) = %v, want ErrInvalidInput", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close failed: %v", err)
	}

	// Verify fail-closed Docker client error sanitization.
	sanitized := sanitizeDockerClientErr(&url.Error{Op: "parse", URL: "tcp://user:secret@host:2375", Err: errors.New("bad")})
	if strings.Contains(sanitized.Error(), "secret") {
		t.Fatalf("sanitizeDockerClientErr leaked secret: %v", sanitized)
	}
}

func TestManagerCreateSecurityHardeningAndCopyTransport(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	cacheDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, ".git", "hooks"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}

	mock := &mockDockerAPI{}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-123",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
		CacheMounts: []CacheMount{
			{Source: cacheDir, Target: "/go/pkg/mod"},
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = sbx.Close(context.Background()) }()

	if sbx.ID() != "ctr-test-123" {
		t.Fatalf("sbx.ID() = %q, want ctr-test-123", sbx.ID())
	}

	mock.mu.Lock()
	opts := mock.createOpts[0]
	entries := append([]tarEntry(nil), mock.tarEntries...)
	mock.mu.Unlock()

	if opts.HostConfig.NetworkMode != "none" {
		t.Fatalf("NetworkMode = %q, want none", opts.HostConfig.NetworkMode)
	}
	if opts.HostConfig.NanoCPUs != 1_000_000_000 {
		t.Fatalf("NanoCPUs = %d, want 1000000000", opts.HostConfig.NanoCPUs)
	}
	if opts.HostConfig.Memory != 1<<30 || opts.HostConfig.MemorySwap != 1<<30 {
		t.Fatalf("Memory/MemorySwap = %d/%d, want %d", opts.HostConfig.Memory, opts.HostConfig.MemorySwap, 1<<30)
	}
	if opts.HostConfig.PidsLimit == nil || *opts.HostConfig.PidsLimit != 256 {
		t.Fatalf("PidsLimit = %v, want 256", opts.HostConfig.PidsLimit)
	}
	if len(opts.Config.Env) != 0 {
		t.Fatalf("Config.Env = %v, want empty (zero secrets)", opts.Config.Env)
	}
	if opts.Config.Labels[LabelManaged] != "true" || opts.Config.Labels[LabelJobID] != "job-123" {
		t.Fatalf("Labels = %v, want managed=true and job_id=job-123", opts.Config.Labels)
	}
	if len(opts.HostConfig.Mounts) != 1 || !opts.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("CacheMounts = %+v, want 1 ReadOnly mount", opts.HostConfig.Mounts)
	}

	var foundMain bool
	for _, e := range entries {
		if strings.Contains(e.name, ".git") {
			t.Fatalf("TAR stream leaked .git entry: %q", e.name)
		}
		if e.name == "main.go" {
			foundMain = true
		}
		if e.mode&0o7000 != 0 {
			t.Fatalf("TAR entry %q retained special mode bits: %o", e.name, e.mode)
		}
	}
	if !foundMain {
		t.Fatalf("expected main.go in TAR entries, got %+v", entries)
	}
}

func TestCopyToContainerEarlyFailureNotMasked(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "big.bin"), bytes.Repeat([]byte("a"), 512*1024), 0o600); err != nil {
		t.Fatalf("write big.bin: %v", err)
	}

	daemonErr := errors.New("daemon HTTP 500")
	mock := &mockDockerAPI{
		copyErr:      daemonErr,
		copyFailFast: true,
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	_, err = mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-copy-err",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if !errors.Is(err, daemonErr) {
		t.Fatalf("got err %v, want underlying %v (not masked by ErrClosedPipe)", err, daemonErr)
	}
}

func TestCacheMountsValidation(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	validCache := t.TempDir()

	tests := []struct {
		name          string
		mounts        []CacheMount
		wantErrSubstr string
	}{
		{
			name:          "forbidden system target /etc rejected",
			mounts:        []CacheMount{{Source: validCache, Target: "/etc/cache"}},
			wantErrSubstr: "forbidden system path",
		},
		{
			name:          "overlapping /workspace target rejected",
			mounts:        []CacheMount{{Source: validCache, Target: "/workspace/cache"}},
			wantErrSubstr: "must not overlap /workspace",
		},
		{
			name:          "overlapping sourceDir rejected",
			mounts:        []CacheMount{{Source: srcDir, Target: "/cache"}},
			wantErrSubstr: "must not overlap source_dir",
		},
		{
			name:          "duplicate targets rejected",
			mounts:        []CacheMount{{Source: validCache, Target: "/cache"}, {Source: validCache, Target: "/cache"}},
			wantErrSubstr: "duplicate cache mount target",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := buildCacheMounts(tc.mounts, srcDir)
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want ErrInvalidInput containing %q", err, tc.wantErrSubstr)
			}
		})
	}
}

func TestDotGitAndSymlinkValidation(t *testing.T) {
	t.Parallel()

	for _, p := range []string{".git", ".GIT", ".git.", "sub/.Git/config", "GIT~1/HEAD"} {
		if !isDotGitPath(p) {
			t.Errorf("isDotGitPath(%q) = false, want true", p)
		}
	}
	if isDotGitPath("src/github.go") {
		t.Errorf("isDotGitPath(src/github.go) = true, want false")
	}

	root := t.TempDir()
	linkPath := filepath.Join(root, "link")
	for _, bad := range []string{"/etc/passwd", `\Windows\System32`, `C:\secret`, "../outside", "a/../../outside"} {
		if err := validateSymlinkTarget(root, linkPath, bad); !errors.Is(err, ErrSymlinkEscape) {
			t.Errorf("validateSymlinkTarget(%q) = %v, want ErrSymlinkEscape", bad, err)
		}
	}
	if err := validateSymlinkTarget(root, linkPath, "sub/ok.txt"); err != nil {
		t.Errorf("validateSymlinkTarget(sub/ok.txt) = %v, want nil", err)
	}
}

func TestBindMountTransportExcludesDotGitAndSetsUser(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatalf("write .git/HEAD: %v", err)
	}

	mock := &mockDockerAPI{}
	mgr, err := NewManager(
		defaultSandboxCfg(),
		WithDockerClient(mock),
		WithTransport(TransportBindMount),
		WithBindUserFunc(func() string { return "1000:1000" }),
	)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-bind",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	mock.mu.Lock()
	opts := mock.createOpts[0]
	mock.mu.Unlock()

	if opts.Config.User != "1000:1000" {
		t.Fatalf("Config.User = %q, want 1000:1000", opts.Config.User)
	}
	if len(opts.HostConfig.Mounts) != 1 || opts.HostConfig.Mounts[0].Target != WorkspaceMountPath {
		t.Fatalf("Mounts = %+v, want 1 bind mount at /workspace", opts.HostConfig.Mounts)
	}
	stagingDir := opts.HostConfig.Mounts[0].Source
	if _, err := os.Stat(filepath.Join(stagingDir, "app.go")); err != nil {
		t.Fatalf("expected app.go in staging dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .git excluded from staging dir, stat err = %v", err)
	}

	if err := sbx.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := os.Stat(stagingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staging dir removed on Close, stat err = %v", err)
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	linkPath := filepath.Join(srcDir, "escape")
	if err := os.Symlink(filepath.Join("..", "outside-secret"), linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows without developer mode: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	for _, mode := range []TransportMode{TransportCopy, TransportBindMount} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			mock := &mockDockerAPI{}
			mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(mode))
			if err != nil {
				t.Fatalf("NewManager failed: %v", err)
			}
			_, err = mgr.Create(context.Background(), CreateRequest{
				JobID:     "job-sym",
				Image:     "graft-sandbox:latest",
				SourceDir: srcDir,
			})
			if !errors.Is(err, ErrSymlinkEscape) {
				t.Fatalf("got err %v, want ErrSymlinkEscape", err)
			}
		})
	}
}

func TestCreateRollbackOnStartFailure(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	mock := &mockDockerAPI{
		startErr: errors.New("daemon start failed"),
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	_, err = mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-rollback",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err == nil || !strings.Contains(err.Error(), "start sandbox container") {
		t.Fatalf("got err %v, want start sandbox container error", err)
	}

	mock.mu.Lock()
	removals := append([]removeCall(nil), mock.removeCalls...)
	mock.mu.Unlock()
	if len(removals) != 1 || !removals[0].opts.Force || !removals[0].opts.RemoveVolumes {
		t.Fatalf("expected forced ContainerRemove rollback, got %+v", removals)
	}
}

func TestExecTimeoutAndInspectPolling(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	mock := &mockDockerAPI{
		runningBeforeOK: 1,
		execHandle: func(_ context.Context, cmd []string) ([]byte, []byte, int, bool) {
			if len(cmd) > 0 && cmd[0] == "sleep" {
				return nil, nil, 0, true
			}
			if len(cmd) > 0 && cmd[0] == "false" {
				return []byte("out"), []byte("err"), 1, false
			}
			return nil, nil, 0, false
		},
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-timeout",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Verify ExecInspect polls past Running=true to observe real ExitCode=1.
	res, err := sbx.Exec(context.Background(), ExecRequest{Cmd: []string{"false"}})
	if err != nil {
		t.Fatalf("Exec(false) err = %v", err)
	}
	if res.ExitCode != 1 || string(res.Stdout) != "out" || string(res.Stderr) != "err" {
		t.Fatalf("unexpected ExecResult: %+v", res)
	}

	// Verify timeout triggers forced teardown.
	_, err = sbx.Exec(context.Background(), ExecRequest{
		Cmd:     []string{"sleep", "60"},
		Timeout: 50 * time.Millisecond,
	})
	if !errors.Is(err, ErrExecTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got err %v, want ErrExecTimeout wrapping DeadlineExceeded", err)
	}

	mock.mu.Lock()
	removals := len(mock.removeCalls)
	mock.mu.Unlock()
	if removals != 1 {
		t.Fatalf("expected 1 forced ContainerRemove on timeout, got %d", removals)
	}
}

func TestExtractDiffCapStagePathsAndHardenedFlags(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	oversized := bytes.Repeat([]byte("x"), MaxDiffBytes+10)

	mock := &mockDockerAPI{
		execHandle: func(_ context.Context, cmd []string) ([]byte, []byte, int, bool) {
			for _, arg := range cmd {
				if arg == "diff" {
					return oversized, nil, 0, false
				}
			}
			return nil, nil, 0, false
		},
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-diff",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = sbx.Close(context.Background()) }()

	// Invalid stage paths rejected.
	for _, bad := range []string{"", ":(top)foo", "-flag", "/etc/passwd", "../x", ".git/config"} {
		if _, err := sbx.ExtractDiff(context.Background(), WithStagePaths(bad)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ExtractDiff(WithStagePaths(%q)) = %v, want ErrInvalidInput", bad, err)
		}
	}

	_, err = sbx.ExtractDiff(context.Background(), WithStagePaths("main.go"))
	if !errors.Is(err, ErrDiffTooLarge) {
		t.Fatalf("got err %v, want ErrDiffTooLarge", err)
	}

	mock.mu.Lock()
	lastCmd := append([]string(nil), mock.execCmds[len(mock.execCmds)-1]...)
	mock.mu.Unlock()

	joined := strings.Join(lastCmd, " ")
	for _, want := range []string{
		"safe.directory=/workspace",
		"core.hooksPath=/dev/null",
		"core.autocrlf=false",
		"core.fsmonitor=false",
		"submodule.recurse=false",
		"diff.noprefix=false",
		"diff --no-ext-diff --no-textconv HEAD --",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("diff cmd %q missing %q", joined, want)
		}
	}
}

func TestCloseIgnoresNotFoundAndIsIdempotent(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	mock := &mockDockerAPI{
		removeErr: errdefs.ErrNotFound,
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-close",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := sbx.Close(context.Background()); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := sbx.Close(context.Background()); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := sbx.Exec(context.Background(), ExecRequest{Cmd: []string{"true"}}); !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("Exec after Close = %v, want ErrSandboxClosed", err)
	}
}

func TestExtractDiffBoundariesUntrackedAndStderrIndependence(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	exactCap := bytes.Repeat([]byte("a"), MaxDiffBytes)
	largeStderr := bytes.Repeat([]byte("w"), MaxDiffBytes+2048)

	mock := &mockDockerAPI{
		execHandle: func(_ context.Context, cmd []string) ([]byte, []byte, int, bool) {
			for _, arg := range cmd {
				if arg == "diff" {
					return exactCap, largeStderr, 0, false
				}
			}
			return nil, nil, 0, false
		},
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-exact-diff",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = sbx.Close(context.Background()) }()

	// Exact MaxDiffBytes stdout + truncated stderr must succeed (stderr noise must not trigger ErrDiffTooLarge).
	diff, err := sbx.ExtractDiff(context.Background(), WithIncludeUntracked())
	if err != nil {
		t.Fatalf("ExtractDiff(exact MaxDiffBytes + large stderr) failed: %v", err)
	}
	if len(diff) != MaxDiffBytes {
		t.Fatalf("len(diff) = %d, want %d", len(diff), MaxDiffBytes)
	}
}

func TestExecCancelJoinsCloseErrorAndConcurrentClose(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	closeErr := errors.New("remove daemon error")
	mock := &mockDockerAPI{
		removeErr: closeErr,
		execHandle: func(_ context.Context, cmd []string) ([]byte, []byte, int, bool) {
			if len(cmd) > 0 && cmd[0] == "block" {
				return nil, nil, 0, true
			}
			return nil, nil, 0, false
		},
	}
	mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	sbx, err := mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-cancel",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	_, err = sbx.Exec(ctx, ExecRequest{Cmd: []string{"block"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if errors.Is(err, ErrExecTimeout) {
		t.Fatalf("caller cancel must not be classified as ErrExecTimeout: %v", err)
	}
	if !errors.Is(err, closeErr) {
		t.Fatalf("expected joined close error %v, got %v", closeErr, err)
	}

	// Concurrent Close calls must all observe the same cached closeErr.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = sbx.Close(context.Background())
		}(i)
	}
	wg.Wait()
	for i, got := range errs {
		if !errors.Is(got, closeErr) {
			t.Errorf("concurrent Close[%d] = %v, want %v", i, got, closeErr)
		}
	}
}

func TestCreateContainerErrorCleansStagingDirAndUtilities(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	stagingBase := t.TempDir()
	mock := &mockDockerAPI{createErr: errors.New("create failed")}
	mgr, err := NewManager(
		defaultSandboxCfg(),
		WithDockerClient(mock),
		WithTransport(TransportBindMount),
		WithStagingBaseDir(stagingBase),
	)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	_, err = mgr.Create(context.Background(), CreateRequest{
		JobID:     "job-create-fail",
		Image:     "graft-sandbox:latest",
		SourceDir: srcDir,
	})
	if err == nil || !strings.Contains(err.Error(), "create sandbox container") {
		t.Fatalf("got err %v, want create sandbox container error", err)
	}
	entries, err := os.ReadDir(stagingBase)
	if err != nil {
		t.Fatalf("ReadDir(stagingBase): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected staging dir cleaned up on ContainerCreate error, found %d entries", len(entries))
	}

	// Exercise removeAllWritable and truncateStderr.
	roDir := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(roDir, 0o700); err != nil {
		t.Fatalf("mkdir roDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "f.txt"), []byte("x"), 0o400); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	if err := removeAllWritable(roDir); err != nil {
		t.Fatalf("removeAllWritable: %v", err)
	}
	longErr := bytes.Repeat([]byte("e"), maxErrStderrPreview+100)
	if got := truncateStderr(longErr); !strings.HasSuffix(got, "... [truncated]") {
		t.Fatalf("truncateStderr did not truncate: len=%d", len(got))
	}
}

func TestSandboxWriteFile(t *testing.T) {
	t.Parallel()

	t.Run("nested file streams parent dirs and payload", func(t *testing.T) {
		t.Parallel()

		srcDir := t.TempDir()
		mock := &mockDockerAPI{}
		mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		sbx, err := mgr.Create(t.Context(), CreateRequest{
			JobID:     "job-write-ok",
			Image:     "graft-sandbox:latest",
			SourceDir: srcDir,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Reset tar entries captured during Create.
		mock.mu.Lock()
		mock.tarEntries = nil
		mock.mu.Unlock()

		want := []byte("package math\n\nfunc Add(a, b int) int { return a + b }\n")
		if err := sbx.WriteFile(t.Context(), "pkg/math/add.go", want); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		mock.mu.Lock()
		entries := append([]tarEntry(nil), mock.tarEntries...)
		mock.mu.Unlock()

		if len(entries) != 3 {
			t.Fatalf("got %d tar entries %+v, want 3 (pkg/, pkg/math/, pkg/math/add.go)", len(entries), entries)
		}
		if entries[0].name != "pkg/" || entries[1].name != "pkg/math/" {
			t.Fatalf("unexpected parent dir entries: %+v", entries[:2])
		}
		if entries[2].name != "pkg/math/add.go" || entries[2].mode != 0o644 || !bytes.Equal(entries[2].body, want) {
			t.Fatalf("unexpected file entry: name=%q mode=%o body=%q", entries[2].name, entries[2].mode, entries[2].body)
		}
	})

	t.Run("validation and error paths", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name          string
			relPath       string
			content       []byte
			closeFirst    bool
			copyErr       error
			wantErr       error
			wantErrSubstr string
		}{
			{
				name:          "empty path",
				relPath:       "   ",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "must not be empty",
			},
			{
				name:          "control char in path",
				relPath:       "a\x00b.go",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "control characters",
			},
			{
				name:          "absolute path",
				relPath:       "/etc/passwd",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "must be relative",
			},
			{
				name:          "windows drive path",
				relPath:       `C:\Windows\win.ini`,
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "must be relative",
			},
			{
				name:          "traversal path",
				relPath:       "pkg/../../secret.txt",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "path traversal",
			},
			{
				name:          "trailing slash directory",
				relPath:       "pkg/",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "must not be a directory",
			},
			{
				name:          "dot git path",
				relPath:       ".git/hooks/pre-commit",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "restricted .git",
			},
			{
				name:          "dot git short alias",
				relPath:       "GIT~1/config",
				content:       []byte("x"),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "restricted .git",
			},
			{
				name:          "content exceeds 256 KiB cap",
				relPath:       "big.txt",
				content:       bytes.Repeat([]byte("a"), MaxWriteFileBytes+1),
				wantErr:       ErrInvalidInput,
				wantErrSubstr: "exceeds",
			},
			{
				name:          "closed sandbox",
				relPath:       "main.go",
				content:       []byte("x"),
				closeFirst:    true,
				wantErr:       ErrSandboxClosed,
				wantErrSubstr: "closed",
			},
			{
				name:          "docker copy error",
				relPath:       "main.go",
				content:       []byte("x"),
				copyErr:       errors.New("daemon unavailable"),
				wantErrSubstr: "copy file",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				srcDir := t.TempDir()
				mock := &mockDockerAPI{}
				mgr, err := NewManager(defaultSandboxCfg(), WithDockerClient(mock), WithTransport(TransportCopy))
				if err != nil {
					t.Fatalf("NewManager: %v", err)
				}
				sbx, err := mgr.Create(t.Context(), CreateRequest{
					JobID:     "job-write-err",
					Image:     "graft-sandbox:latest",
					SourceDir: srcDir,
				})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				if tc.closeFirst {
					if err := sbx.Close(t.Context()); err != nil {
						t.Fatalf("Close: %v", err)
					}
				}
				if tc.copyErr != nil {
					mock.mu.Lock()
					mock.copyErr = tc.copyErr
					mock.mu.Unlock()
				}

				err = sbx.WriteFile(t.Context(), tc.relPath, tc.content)
				if err == nil {
					t.Fatalf("WriteFile(%q) succeeded, want error %q", tc.relPath, tc.wantErrSubstr)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("WriteFile(%q) err = %v, want errors.Is(_, %v)", tc.relPath, err, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("WriteFile(%q) err = %q, want substring %q", tc.relPath, err.Error(), tc.wantErrSubstr)
				}
			})
		}
	})
}
