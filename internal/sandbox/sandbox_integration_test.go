package sandbox_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/sandbox"
)

const defaultTestSandboxImage = "graft-sandbox-test:latest"

func integrationImage() string {
	if v := strings.TrimSpace(os.Getenv("TEST_SANDBOX_IMAGE")); v != "" {
		return v
	}
	return defaultTestSandboxImage
}

func requireDockerDaemon(t *testing.T) *client.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Docker sandbox integration test in -short mode")
	}
	mustFail := strings.TrimSpace(os.Getenv("TEST_SANDBOX_IMAGE")) != "" || strings.EqualFold(os.Getenv("CI"), "true")

	cli, err := client.New(client.FromEnv)
	if err != nil {
		if mustFail {
			t.Fatalf("docker client unavailable in CI: %v", err)
		}
		t.Skipf("docker client unavailable: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		if mustFail {
			t.Fatalf("docker daemon unreachable in CI: %v", err)
		}
		t.Skipf("docker daemon unreachable: %v", err)
	}
	return cli
}

func integrationSandboxConfig() config.SandboxConfig {
	return config.SandboxConfig{
		DockerHost: os.Getenv("DOCKER_HOST"),
		CPUCores:   1.0,
		MemoryMB:   1024,
		PidsLimit:  256,
		MaxRetries: 3,
	}
}

func TestSandboxNetworkIsolation(t *testing.T) {
	requireDockerDaemon(t)

	ctx := context.Background()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# test\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	mgr, err := sandbox.NewManager(integrationSandboxConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	sbx, err := mgr.Create(ctx, sandbox.CreateRequest{
		JobID:     "int-net-iso",
		Image:     integrationImage(),
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = sbx.Close(ctx) }()

	// Verify only loopback interface exists.
	netRes, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"ls", "/sys/class/net"},
		Timeout: 10 * time.Second,
	})
	if err != nil || netRes.ExitCode != 0 {
		t.Fatalf("ls /sys/class/net failed: err=%v exit=%d", err, netRes.ExitCode)
	}
	ifaces := strings.Fields(string(netRes.Stdout))
	if len(ifaces) != 1 || ifaces[0] != "lo" {
		t.Fatalf("expected only [lo] in /sys/class/net, got %v", ifaces)
	}

	// Outbound HTTP must fail (and curl binary must exist, i.e. exit != 127).
	curlRes, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"curl", "-fsS", "--max-time", "3", "https://example.com"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("exec curl: %v", err)
	}
	if curlRes.ExitCode == 0 || curlRes.ExitCode == 127 {
		t.Fatalf("expected curl network failure (non-zero, non-127), got exit %d", curlRes.ExitCode)
	}

	// Outbound DNS must fail (and nslookup binary must exist, i.e. exit != 127).
	dnsRes, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"nslookup", "example.com"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("exec nslookup: %v", err)
	}
	if dnsRes.ExitCode == 0 || dnsRes.ExitCode == 127 {
		t.Fatalf("expected nslookup network failure (non-zero, non-127), got exit %d", dnsRes.ExitCode)
	}
}

func TestSandboxCgroupsAndTimeoutTeardown(t *testing.T) {
	cli := requireDockerDaemon(t)

	ctx := context.Background()
	srcDir := t.TempDir()
	jobID := "int-cgroups-timeout"

	mgr, err := sandbox.NewManager(integrationSandboxConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	sbx, err := mgr.Create(ctx, sandbox.CreateRequest{
		JobID:     jobID,
		Image:     integrationImage(),
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = sbx.Close(ctx) }()

	// Verify cgroups v2 limits inside container (must exit 0).
	cgRes, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"sh", "-c", "cat /sys/fs/cgroup/cpu.max; echo '---'; cat /sys/fs/cgroup/memory.max; echo '---'; cat /sys/fs/cgroup/pids.max"},
		Timeout: 10 * time.Second,
	})
	if err != nil || cgRes.ExitCode != 0 {
		t.Fatalf("read cgroups failed: err=%v exit=%d stderr=%s", err, cgRes.ExitCode, string(cgRes.Stderr))
	}
	parts := strings.Split(string(cgRes.Stdout), "---")
	if len(parts) != 3 {
		t.Fatalf("expected 3 cgroup sections, got %d:\n%s", len(parts), string(cgRes.Stdout))
	}
	if got := strings.TrimSpace(parts[0]); got != "100000 100000" {
		t.Errorf("cpu.max = %q, want %q", got, "100000 100000")
	}
	if got := strings.TrimSpace(parts[1]); got != "1073741824" {
		t.Errorf("memory.max = %q, want %q", got, "1073741824")
	}
	if got := strings.TrimSpace(parts[2]); got != "256" {
		t.Errorf("pids.max = %q, want %q", got, "256")
	}

	// Trigger timeout on hung sleep 60 and verify forced teardown.
	_, err = sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"sleep", "60"},
		Timeout: 2 * time.Second,
	})
	if !errors.Is(err, sandbox.ErrExecTimeout) {
		t.Fatalf("expected ErrExecTimeout, got %v", err)
	}

	// Verify zero orphan containers remain for this jobID.
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", sandbox.LabelJobID+"="+jobID),
	})
	if err != nil {
		t.Fatalf("ContainerList: %v", err)
	}
	if len(listed.Items) != 0 {
		t.Fatalf("expected 0 orphan containers, found %d", len(listed.Items))
	}
}

func TestSandboxZeroSecretEnv(t *testing.T) {
	requireDockerDaemon(t)

	t.Setenv("GITHUB_PRIVATE_KEY_PATH", "/secret/key.pem")
	t.Setenv("LLM_API_KEY", "dummy-secret-llm-key")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/graft")

	ctx := context.Background()
	srcDir := t.TempDir()

	mgr, err := sandbox.NewManager(integrationSandboxConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	sbx, err := mgr.Create(ctx, sandbox.CreateRequest{
		JobID:     "int-zero-env",
		Image:     integrationImage(),
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = sbx.Close(ctx) }()

	res, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"env"},
		Timeout: 10 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("exec env failed: err=%v exit=%d stderr=%s", err, res.ExitCode, string(res.Stderr))
	}
	envOut := string(res.Stdout)
	for _, forbidden := range []string{"GITHUB_PRIVATE_KEY_PATH", "LLM_API_KEY", "DATABASE_URL", "dummy-secret-llm-key"} {
		if strings.Contains(envOut, forbidden) {
			t.Fatalf("sandbox env leaked %q:\n%s", forbidden, envOut)
		}
	}
}

func TestSandboxHostGitRoundTrip(t *testing.T) {
	requireDockerDaemon(t)

	modes := []sandbox.TransportMode{sandbox.TransportCopy}
	if runtime.GOOS == "linux" {
		modes = append(modes, sandbox.TransportBindMount)
	}

	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			bareDir := filepath.Join(tmp, "remote.git")
			seedDir := filepath.Join(tmp, "seed")

			runGit := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.CommandContext(ctx, "git", args...)
				if dir != "" {
					cmd.Dir = dir
				}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
			}
			runGit("", "init", "--bare", bareDir)
			runGit("", "init", seedDir)
			if err := os.WriteFile(filepath.Join(seedDir, "hello.txt"), []byte("hello world\n"), 0o600); err != nil {
				t.Fatalf("write seed file: %v", err)
			}
			runGit(seedDir, "add", "hello.txt")
			runGit(seedDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-m", "initial")
			runGit(seedDir, "remote", "add", "origin", bareDir)
			runGit(seedDir, "push", "origin", "HEAD:refs/heads/main")
			runGit("", "--git-dir="+bareDir, "symbolic-ref", "HEAD", "refs/heads/main")

			gitMgr := hostgit.NewManager(hostgit.WithAllowLocalRepos())
			ws, err := gitMgr.Clone(ctx, hostgit.CloneRequest{RepoURL: bareDir})
			if err != nil {
				t.Fatalf("hostgit.Clone: %v", err)
			}
			defer func() { _ = ws.Close() }()

			sbxMgr, err := sandbox.NewManager(integrationSandboxConfig())
			if err != nil {
				t.Fatalf("sandbox.NewManager: %v", err)
			}
			defer func() { _ = sbxMgr.Close() }()

			sbx, err := sbxMgr.Create(ctx, sandbox.CreateRequest{
				JobID:     "int-roundtrip-" + string(mode),
				Image:     integrationImage(),
				SourceDir: ws.WorkTreePath(),
				Transport: mode,
			})
			if err != nil {
				t.Fatalf("sandbox.Create: %v", err)
			}
			defer func() { _ = sbx.Close(ctx) }()

			// Edit hello.txt inside the isolated sandbox.
			editRes, err := sbx.Exec(ctx, sandbox.ExecRequest{
				Cmd:     []string{"sh", "-c", "printf 'hello graft\\n' > /workspace/hello.txt"},
				Timeout: 10 * time.Second,
			})
			if err != nil || editRes.ExitCode != 0 {
				t.Fatalf("edit inside sandbox failed: err=%v exit=%d stderr=%s", err, editRes.ExitCode, string(editRes.Stderr))
			}

			diff, err := sbx.ExtractDiff(ctx)
			if err != nil {
				t.Fatalf("ExtractDiff: %v", err)
			}
			if !strings.Contains(string(diff), "+hello graft") {
				t.Fatalf("unexpected diff:\n%s", string(diff))
			}

			// Validate and apply extracted diff back on the host workspace.
			if err := gitMgr.CheckPatch(ctx, ws, diff); err != nil {
				t.Fatalf("hostgit.CheckPatch: %v", err)
			}
			sha, err := gitMgr.ApplyAndCommit(ctx, ws, hostgit.CommitRequest{
				Diff:        diff,
				Branch:      "graft/fix-roundtrip",
				Message:     "fix: update hello.txt from sandbox",
				AuthorName:  "Graft Bot",
				AuthorEmail: "graft-bot@example.com",
			})
			if err != nil {
				t.Fatalf("hostgit.ApplyAndCommit: %v", err)
			}
			if len(sha) != 40 {
				t.Fatalf("unexpected commit sha: %q", sha)
			}
		})
	}
}
