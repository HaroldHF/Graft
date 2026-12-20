package sandbox

import (
	"context"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/HaroldHF/Graft/internal/config"
)

const maxPidsLimit = int64(1 << 20)

var forbiddenCacheTargets = []string{
	"/",
	"/proc",
	"/sys",
	"/dev",
	"/etc",
	"/bin",
	"/sbin",
	"/usr",
	"/lib",
	"/lib64",
}

// Option configures a sandbox Manager.
type Option func(*Manager)

// WithDockerClient injects a custom DockerAPI implementation (e.g. a mock in
// unit tests).
func WithDockerClient(api DockerAPI) Option {
	return func(m *Manager) {
		m.api = api
	}
}

// WithTransport sets the default workspace transport mode. Defaults to
// TransportAuto (bind mount on Linux, CopyToContainer on non-Linux).
func WithTransport(mode TransportMode) Option {
	return func(m *Manager) {
		m.transportMode = mode
	}
}

// WithCleanupTimeout overrides the bounded timeout used for forced container
// removal on Close and timeout teardown.
func WithCleanupTimeout(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.cleanupTimeout = d
		}
	}
}

// WithBindUserFunc overrides the uid:gid resolver used by BindMountTransport.
func WithBindUserFunc(fn func() string) Option {
	return func(m *Manager) {
		m.bindUserFunc = fn
	}
}

// WithStagingBaseDir sets the parent directory for BindMountTransport staging
// directories.
func WithStagingBaseDir(dir string) Option {
	return func(m *Manager) {
		m.stagingBaseDir = dir
	}
}

// Manager implements SandboxManager using the Moby Engine Go SDK (ADR-002).
type Manager struct {
	cfg            config.SandboxConfig
	api            DockerAPI
	transportMode  TransportMode
	cleanupTimeout time.Duration
	bindUserFunc   func() string
	stagingBaseDir string
}

// NewManager constructs a sandbox Manager backed by the Moby Engine Go SDK.
func NewManager(cfg config.SandboxConfig, opts ...Option) (*Manager, error) {
	if err := validateSandboxConfig(cfg); err != nil {
		return nil, err
	}

	m := &Manager{
		cfg:            cfg,
		transportMode:  TransportAuto,
		cleanupTimeout: DefaultCleanupTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}

	if m.api == nil {
		api, err := newDockerClient(cfg)
		if err != nil {
			return nil, err
		}
		m.api = api
	}
	return m, nil
}

func validateSandboxConfig(cfg config.SandboxConfig) error {
	switch {
	case math.IsNaN(cfg.CPUCores) || math.IsInf(cfg.CPUCores, 0):
		return fmt.Errorf("%w: sandbox CPU cores must be finite", ErrInvalidInput)
	case cfg.CPUCores < config.MinSandboxCPUCores || cfg.CPUCores > config.MaxSandboxCPUCores:
		return fmt.Errorf("%w: sandbox CPU cores must be between %.2f and %.0f", ErrInvalidInput, config.MinSandboxCPUCores, config.MaxSandboxCPUCores)
	case cfg.MemoryMB < config.MinSandboxMemoryMB || cfg.MemoryMB > config.MaxSandboxMemoryMB:
		return fmt.Errorf("%w: sandbox memory_mb must be between %d and %d", ErrInvalidInput, config.MinSandboxMemoryMB, config.MaxSandboxMemoryMB)
	case cfg.PidsLimit <= 0 || cfg.PidsLimit > maxPidsLimit:
		return fmt.Errorf("%w: sandbox pids_limit must be between 1 and %d", ErrInvalidInput, maxPidsLimit)
	}
	return nil
}

// Create provisions an isolated container with NetworkMode: "none", cgroup
// limits, zero-secret Config.Env, and a clean /workspace copy.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (Sandbox, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if strings.TrimSpace(req.JobID) == "" {
		return nil, fmt.Errorf("%w: job_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(req.Image) == "" {
		return nil, fmt.Errorf("%w: image is required", ErrInvalidInput)
	}
	if strings.TrimSpace(req.SourceDir) == "" {
		return nil, fmt.Errorf("%w: source_dir is required", ErrInvalidInput)
	}
	info, err := os.Stat(req.SourceDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: source_dir must be an existing directory", ErrInvalidInput)
	}

	cacheMounts, err := buildCacheMounts(req.CacheMounts, req.SourceDir)
	if err != nil {
		return nil, err
	}

	transport, err := m.resolveTransport(req.Transport)
	if err != nil {
		return nil, err
	}

	pidsLimit := m.cfg.PidsLimit
	memBytes := m.cfg.MemoryBytes()

	containerCfg := &container.Config{
		Image:      req.Image,
		Cmd:        []string{"tail", "-f", "/dev/null"},
		WorkingDir: WorkspaceMountPath,
		Env:        []string{}, // Zero secrets inside sandbox (T-03).
		Labels: map[string]string{
			LabelManaged: "true",
			LabelJobID:   req.JobID,
		},
	}
	hostCfg := &container.HostConfig{
		NetworkMode: "none", // Hardcoded, non-overridable (FR-04, ADR-002).
		CapDrop:     []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges:true"},
		Mounts:      cacheMounts,
		Resources: container.Resources{
			NanoCPUs:   m.cfg.NanoCPUs(),
			Memory:     memBytes,
			MemorySwap: memBytes,
			PidsLimit:  &pidsLimit,
		},
	}

	stagingCleanup, err := transport.PrepareContainer(ctx, req.SourceDir, containerCfg, hostCfg)
	if err != nil {
		return nil, fmt.Errorf("prepare workspace transport: %w", err)
	}

	created, err := m.api.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     containerCfg,
		HostConfig: hostCfg,
	})
	if err != nil {
		if stagingCleanup != nil {
			_ = stagingCleanup()
		}
		return nil, fmt.Errorf("create sandbox container: %w", err)
	}

	sbx := &containerSandbox{
		id:             created.ID,
		api:            m.api,
		cleanupTimeout: m.cleanupTimeout,
		stagingCleanup: stagingCleanup,
	}

	if _, err := m.api.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		_ = sbx.Close(ctx)
		return nil, fmt.Errorf("start sandbox container: %w", err)
	}

	if err := transport.PopulateWorkspace(ctx, m.api, created.ID, req.SourceDir, sbx.Exec); err != nil {
		_ = sbx.Close(ctx)
		return nil, fmt.Errorf("populate sandbox workspace: %w", err)
	}

	return sbx, nil
}

// ForceRemove forcibly removes a container and its anonymous volumes using an
// independent bounded cleanup context.
//
//nolint:contextcheck // Cleanup must run with an independent bounded context even when caller ctx is nil or canceled.
func (m *Manager) ForceRemove(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return fmt.Errorf("%w: container_id is required", ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cleanupTimeout)
	defer cancel()

	_, err := m.api.ContainerRemove(cleanupCtx, containerID, client.ContainerRemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	})
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("force remove container %s: %w", containerID, err)
	}
	return nil
}

// Close releases underlying Docker SDK client resources.
func (m *Manager) Close() error {
	if m.api == nil {
		return nil
	}
	return m.api.Close()
}

func (m *Manager) resolveTransport(reqMode TransportMode) (WorkspaceTransport, error) {
	mode := reqMode
	if mode == "" {
		mode = m.transportMode
	}
	if mode == "" || mode == TransportAuto {
		if runtime.GOOS == "linux" {
			mode = TransportBindMount
		} else {
			mode = TransportCopy
		}
	}

	switch mode {
	case TransportBindMount:
		return NewBindMountTransport(m.stagingBaseDir, m.bindUserFunc), nil
	case TransportCopy:
		return NewCopyToContainerTransport(), nil
	default:
		return nil, fmt.Errorf("%w: unknown transport mode %q", ErrInvalidInput, mode)
	}
}

func buildCacheMounts(mounts []CacheMount, sourceDir string) ([]mount.Mount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	realSourceDir, err := resolveRealRoot(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid source_dir", ErrInvalidInput)
	}

	seenTargets := make(map[string]struct{}, len(mounts))
	out := make([]mount.Mount, 0, len(mounts))
	for _, cm := range mounts {
		if strings.TrimSpace(cm.Source) == "" || strings.TrimSpace(cm.Target) == "" {
			return nil, fmt.Errorf("%w: cache mount source and target are required", ErrInvalidInput)
		}
		if hasControlChars(cm.Source) || hasControlChars(cm.Target) || strings.ContainsRune(cm.Target, '\\') {
			return nil, fmt.Errorf("%w: cache mount contains forbidden characters", ErrInvalidInput)
		}
		if !filepath.IsAbs(cm.Source) {
			return nil, fmt.Errorf("%w: cache mount source %q must be absolute", ErrInvalidInput, cm.Source)
		}
		linfo, err := os.Lstat(cm.Source)
		if err != nil || !linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: cache mount source %q must be an existing non-symlink directory", ErrInvalidInput, cm.Source)
		}
		realCacheSrc, err := filepath.EvalSymlinks(cm.Source)
		if err != nil {
			return nil, fmt.Errorf("%w: cache mount source %q could not be resolved", ErrInvalidInput, cm.Source)
		}
		realCacheSrc = filepath.Clean(realCacheSrc)
		if pathsOverlap(realCacheSrc, realSourceDir) {
			return nil, fmt.Errorf("%w: cache mount source %q must not overlap source_dir", ErrInvalidInput, cm.Source)
		}

		if !path.IsAbs(cm.Target) {
			return nil, fmt.Errorf("%w: cache mount target %q must be absolute", ErrInvalidInput, cm.Target)
		}
		cleanTarget := path.Clean(cm.Target)
		if cleanTarget == WorkspaceMountPath || strings.HasPrefix(cleanTarget, WorkspaceMountPath+"/") {
			return nil, fmt.Errorf("%w: cache mount target %q must not overlap %s", ErrInvalidInput, cm.Target, WorkspaceMountPath)
		}
		for _, forbidden := range forbiddenCacheTargets {
			if cleanTarget == forbidden || (forbidden != "/" && strings.HasPrefix(cleanTarget, forbidden+"/")) {
				return nil, fmt.Errorf("%w: cache mount target %q overlaps forbidden system path %q", ErrInvalidInput, cm.Target, forbidden)
			}
		}
		if _, dup := seenTargets[cleanTarget]; dup {
			return nil, fmt.Errorf("%w: duplicate cache mount target %q", ErrInvalidInput, cleanTarget)
		}
		seenTargets[cleanTarget] = struct{}{}

		out = append(out, mount.Mount{
			Type:     mount.TypeBind,
			Source:   realCacheSrc,
			Target:   cleanTarget,
			ReadOnly: true, // Always forced read-only (ADR-002, T-02).
		})
	}
	return out, nil
}

func pathsOverlap(a, b string) bool {
	if rel, err := filepath.Rel(a, b); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	if rel, err := filepath.Rel(b, a); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	return false
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
