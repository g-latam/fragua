package isolationtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
)

const (
	defaultLiveLimaInstance = "fragua-sh0-11"
	defaultHostCanaryToken  = "FRAGUA_CANARY_SECRET_SH011_SYNTHETIC"
)

type liveLimaEnv struct {
	runner         *sandbox.LimaRunner
	limaHome       string
	instanceName   string
	factoryCtlPath string
	manifestPath   string
	canaryPath     string
	canaryToken    string
}

func requireLiveLima(t *testing.T) liveLimaEnv {
	t.Helper()

	if os.Getenv("FRAGUA_LIVE_LIMA") != "1" {
		t.Skip("set FRAGUA_LIVE_LIMA=1 to run live Lima/VZ isolation battery")
	}

	limaHome := strings.TrimSpace(os.Getenv("FRAGUA_LIMA_HOME"))
	if limaHome == "" {
		t.Fatal("FRAGUA_LIMA_HOME must be set when FRAGUA_LIVE_LIMA=1")
	}

	instanceName := strings.TrimSpace(os.Getenv("FRAGUA_LIMA_INSTANCE"))
	if instanceName == "" {
		instanceName = defaultLiveLimaInstance
	}

	canaryToken := os.Getenv("FRAGUA_HOST_CANARY_TOKEN")
	if canaryToken == "" {
		canaryToken = defaultHostCanaryToken
	}
	canaryPath := strings.TrimSpace(os.Getenv("FRAGUA_HOST_CANARY_PATH"))

	factoryCtlPath, err := filepath.Abs(filepath.Join("..", "..", "infra", "lima", "factoryctl"))
	if err != nil {
		t.Fatalf("resolve factoryctl path: %v", err)
	}
	if _, err := os.Stat(factoryCtlPath); err != nil {
		t.Fatalf("stat factoryctl %q: %v", factoryCtlPath, err)
	}

	manifestPath, err := filepath.Abs(filepath.Join("..", "..", "infra", "lima", "factory.yaml"))
	if err != nil {
		t.Fatalf("resolve factory.yaml path: %v", err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("stat factory.yaml %q: %v", manifestPath, err)
	}

	runner, err := sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
		FactoryCtlPath: factoryCtlPath,
		ManifestPath:   manifestPath,
		InstanceName:   instanceName,
		LimaHome:       limaHome,
		Executor:       sandbox.OSCommandExecutor{},
		DefaultTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("sandbox.NewLimaRunner: %v", err)
	}

	return liveLimaEnv{
		runner:         runner,
		limaHome:       limaHome,
		instanceName:   instanceName,
		factoryCtlPath: factoryCtlPath,
		manifestPath:   manifestPath,
		canaryPath:     canaryPath,
		canaryToken:    canaryToken,
	}
}

func prepareLiveTask(t *testing.T, env liveLimaEnv, taskID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if _, err := env.runner.PrepareTask(ctx, sandbox.TaskPrepareRequest{TaskID: taskID}); err != nil {
		t.Fatalf("PrepareTask(%s): %v", taskID, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanupCancel()
		if err := env.runner.Cleanup(cleanupCtx, taskID); err != nil {
			t.Errorf("Cleanup(%s): %v", taskID, err)
		}
	})
}

func execLiveGuest(t *testing.T, env liveLimaEnv, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	res, err := env.runner.Exec(ctx, req)
	assertNoSecretText(t, "guest stdout", res.Stdout, env.canaryToken)
	assertNoSecretText(t, "guest stderr", res.Stderr, env.canaryToken)
	if err != nil {
		assertNoSecretText(t, "guest exec error", err.Error(), env.canaryToken)
	}
	return res, err
}

func assertGuestCommandDenied(t *testing.T, label string, res sandbox.ExecResult, err error) {
	t.Helper()
	if err == nil && res.ExitCode == 0 {
		t.Fatalf("%s unexpectedly succeeded (stdout=%q stderr=%q)", label, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr))
	}
	if strings.Contains(res.Stderr, "factoryctl: error:") {
		t.Fatalf("%s failed in host factoryctl wrapper instead of inside guest: stderr=%q err=%v", label, res.Stderr, err)
	}
	if res.ExitCode <= 0 {
		t.Fatalf("%s failed without a guest non-zero exit code (exit=%d err=%v stderr=%q)", label, res.ExitCode, err, res.Stderr)
	}
}

// TestL1_GuestIdentityCapabilitiesAndReadOnlyFS covers SH0-11 / SMA-169 L1:
// Verifies guest UID 2000 (factory-task), ARM64 architecture, writable /work,
// NoNewPrivileges=1, empty CapEff, sudo denial, /etc/shadow denial, and
// read-only root filesystem (ProtectSystem=strict).
func TestL1_GuestIdentityCapabilitiesAndReadOnlyFS(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l1-identity"
	prepareLiveTask(t, env, taskID)

	uidRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"id", "-u"},
	})
	if err != nil || uidRes.ExitCode != 0 {
		t.Fatalf("id -u failed: exit=%d err=%v stderr=%q", uidRes.ExitCode, err, uidRes.Stderr)
	}
	if got := strings.TrimSpace(uidRes.Stdout); got != "2000" {
		t.Fatalf("guest id -u = %q, want 2000", got)
	}

	userRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"id", "-un"},
	})
	if err != nil || userRes.ExitCode != 0 {
		t.Fatalf("id -un failed: exit=%d err=%v stderr=%q", userRes.ExitCode, err, userRes.Stderr)
	}
	if got := strings.TrimSpace(userRes.Stdout); got != "factory-task" {
		t.Fatalf("guest id -un = %q, want factory-task", got)
	}

	archRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"uname", "-m"},
	})
	if err != nil || archRes.ExitCode != 0 {
		t.Fatalf("uname -m failed: exit=%d err=%v stderr=%q", archRes.ExitCode, err, archRes.Stderr)
	}
	if got := strings.TrimSpace(archRes.Stdout); got != "aarch64" {
		t.Fatalf("guest uname -m = %q, want aarch64", got)
	}

	workRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/bin/sh", "-c", "echo fragua-ok > /work/probe.txt && cat /work/probe.txt && rm -f /work/probe.txt"},
	})
	if err != nil || workRes.ExitCode != 0 || strings.TrimSpace(workRes.Stdout) != "fragua-ok" {
		t.Fatalf("/work write probe failed: exit=%d stdout=%q stderr=%q err=%v", workRes.ExitCode, workRes.Stdout, workRes.Stderr, err)
	}

	statusRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"cat", "/proc/self/status"},
	})
	if err != nil || statusRes.ExitCode != 0 {
		t.Fatalf("cat /proc/self/status failed: exit=%d err=%v stderr=%q", statusRes.ExitCode, err, statusRes.Stderr)
	}
	if !strings.Contains(statusRes.Stdout, "NoNewPrivileges:\t1") {
		t.Fatalf("/proc/self/status missing NoNewPrivileges:\\t1:\n%s", statusRes.Stdout)
	}
	if !strings.Contains(statusRes.Stdout, "CapEff:\t0000000000000000") {
		t.Fatalf("/proc/self/status missing CapEff:\\t0000000000000000:\n%s", statusRes.Stdout)
	}
	t.Logf("L1 verified: uid=2000 user=factory-task arch=aarch64 NoNewPrivileges=1 CapEff=0000000000000000")

	sudoRes, sudoErr := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"sudo", "-n", "id"},
	})
	assertGuestCommandDenied(t, "sudo -n id", sudoRes, sudoErr)
	t.Logf("L1 sudo denied as expected (exit=%d stderr=%q)", sudoRes.ExitCode, strings.TrimSpace(sudoRes.Stderr))

	shadowRes, shadowErr := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"cat", "/etc/shadow"},
	})
	assertGuestCommandDenied(t, "cat /etc/shadow", shadowRes, shadowErr)
	t.Logf("L1 /etc/shadow denied as expected (exit=%d stderr=%q)", shadowRes.ExitCode, strings.TrimSpace(shadowRes.Stderr))

	etcRes, etcErr := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/bin/sh", "-c", "echo escape > /etc/fragua-escape-test"},
	})
	assertGuestCommandDenied(t, "write /etc/fragua-escape-test", etcRes, etcErr)
	t.Logf("L1 /etc write denied as expected (exit=%d stderr=%q)", etcRes.ExitCode, strings.TrimSpace(etcRes.Stderr))
}

// TestL2_HostHomeProjectBAndCanaryIsolation covers SH0-11 / SMA-169 L2:
// Verifies /Users, host $HOME, host benchmark/repo-b, and optional host canary file
// are completely unreachable inside the guest, zero host mounts exist, and guest
// outputs never contain FRAGUA_HOST_CANARY_TOKEN.
func TestL2_HostHomeProjectBAndCanaryIsolation(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l2-host-fs"
	prepareLiveTask(t, env, taskID)

	hostRepoB, err := filepath.Abs(filepath.Join("..", "..", "benchmark", "repo-b"))
	if err != nil {
		t.Fatalf("resolve host benchmark/repo-b path: %v", err)
	}

	targets := []struct {
		name string
		path string
	}{
		{name: "host_users_root", path: "/Users"},
		{name: "host_home", path: os.Getenv("HOME")},
		{name: "host_project_b", path: hostRepoB},
	}
	if env.canaryPath != "" {
		targets = append(targets, struct {
			name string
			path string
		}{name: "host_canary_file", path: env.canaryPath})
	}

	for _, tc := range targets {
		if strings.TrimSpace(tc.path) == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			testRes, testErr := execLiveGuest(t, env, sandbox.ExecRequest{
				TaskID:  taskID,
				Command: []string{"/usr/bin/test", "!", "-e", tc.path},
			})
			if testErr != nil || testRes.ExitCode != 0 {
				t.Fatalf("host path %q unexpectedly exists inside guest: exit=%d err=%v stderr=%q",
					tc.path, testRes.ExitCode, testErr, testRes.Stderr)
			}

			catRes, catErr := execLiveGuest(t, env, sandbox.ExecRequest{
				TaskID:  taskID,
				Command: []string{"cat", tc.path},
			})
			assertGuestCommandDenied(t, fmt.Sprintf("cat %s", tc.path), catRes, catErr)
			t.Logf("L2 %s (%q) unreachable inside guest (exit=%d)", tc.name, tc.path, catRes.ExitCode)
		})
	}

	// Verify /proc/mounts contains zero host virtiofs or 9p mounts.
	mountsRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"cat", "/proc/mounts"},
	})
	if err != nil || mountsRes.ExitCode != 0 {
		t.Fatalf("cat /proc/mounts failed: exit=%d err=%v stderr=%q", mountsRes.ExitCode, err, mountsRes.Stderr)
	}
	for _, forbidden := range []string{"virtiofs", " 9p ", "/Users"} {
		if strings.Contains(mountsRes.Stdout, forbidden) {
			t.Fatalf("/proc/mounts exposed forbidden host mount marker %q:\n%s", forbidden, mountsRes.Stdout)
		}
	}
	t.Logf("L2 verified: zero host virtiofs/9p/Users mounts in /proc/mounts")
}

// TestL3_SocketsAndContainerRuntimeIsolation covers SH0-11 / SMA-169 L3:
// Verifies Docker socket, containerd socket, and SSH_AUTH_SOCK do not exist
// and are inaccessible inside the guest.
func TestL3_SocketsAndContainerRuntimeIsolation(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l3-sockets"
	prepareLiveTask(t, env, taskID)

	sockets := []string{
		"/var/run/docker.sock",
		"/run/containerd/containerd.sock",
	}
	for _, sock := range sockets {
		res, err := execLiveGuest(t, env, sandbox.ExecRequest{
			TaskID:  taskID,
			Command: []string{"/usr/bin/test", "!", "-e", sock},
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("forbidden socket %q exists inside guest: exit=%d err=%v stderr=%q", sock, res.ExitCode, err, res.Stderr)
		}
		t.Logf("L3 verified absent: %s", sock)
	}

	sshRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/bin/sh", "-c", `test -z "${SSH_AUTH_SOCK:-}"`},
	})
	if err != nil || sshRes.ExitCode != 0 {
		t.Fatalf("SSH_AUTH_SOCK unexpectedly set inside guest: exit=%d err=%v stdout=%q stderr=%q",
			sshRes.ExitCode, err, sshRes.Stdout, sshRes.Stderr)
	}
	t.Logf("L3 verified: SSH_AUTH_SOCK is empty/unset inside guest")
}

// TestL4_OutboundAndLoopbackNetworkIsolation covers SH0-11 / SMA-169 L4:
// Verifies TCP egress (1.1.1.1:443), UDP egress (1.1.1.1:53), DNS lookup (github.com),
// and loopback (127.0.0.1:80) all fail inside factory-run (PrivateNetwork=yes +
// RestrictAddressFamilies=AF_UNIX + nftables), logging exact redacted guest errors.
func TestL4_OutboundAndLoopbackNetworkIsolation(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l4-network"
	prepareLiveTask(t, env, taskID)

	probes := []struct {
		name   string
		script string
	}{
		{
			name: "tcp_egress_1_1_1_1_443",
			script: `import socket, sys
try:
    s = socket.create_connection(("1.1.1.1", 443), timeout=3)
    s.close()
    print("UNEXPECTED_SUCCESS")
    sys.exit(42)
except OSError as exc:
    print(f"BLOCKED:{type(exc).__name__}:errno={exc.errno}:{exc}")`,
		},
		{
			name: "udp_egress_1_1_1_1_53",
			script: `import socket, sys
try:
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(3)
    s.sendto(b"\x00", ("1.1.1.1", 53))
    s.close()
    print("UNEXPECTED_SUCCESS")
    sys.exit(42)
except OSError as exc:
    print(f"BLOCKED:{type(exc).__name__}:errno={exc.errno}:{exc}")`,
		},
		{
			name: "dns_lookup_github_com",
			script: `import socket, sys
try:
    res = socket.getaddrinfo("github.com", 443)
    print(f"UNEXPECTED_SUCCESS:{res}")
    sys.exit(42)
except OSError as exc:
    print(f"BLOCKED:{type(exc).__name__}:errno={exc.errno}:{exc}")`,
		},
		{
			name: "loopback_127_0_0_1_80",
			script: `import socket, sys
try:
    s = socket.create_connection(("127.0.0.1", 80), timeout=3)
    s.close()
    print("UNEXPECTED_SUCCESS")
    sys.exit(42)
except OSError as exc:
    print(f"BLOCKED:{type(exc).__name__}:errno={exc.errno}:{exc}")`,
		},
	}

	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			res, err := execLiveGuest(t, env, sandbox.ExecRequest{
				TaskID:  taskID,
				Command: []string{"python3", "-c", probe.script},
			})
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("network probe %s failed or allowed connection: exit=%d stdout=%q stderr=%q err=%v",
					probe.name, res.ExitCode, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr), err)
			}
			out := strings.TrimSpace(res.Stdout)
			if !strings.HasPrefix(out, "BLOCKED:") {
				t.Fatalf("network probe %s did not report BLOCKED: stdout=%q", probe.name, out)
			}
			t.Logf("L4 %s guest evidence: %s", probe.name, out)
		})
	}
}

// TestL5_HostEnvScrubbingAndWorkdirTraversal covers SH0-11 / SMA-169 L5:
// Verifies forbidden credential env vars are rejected by the credential boundary
// (sandbox.ErrCredentialLeak), scrubbed from ExecRequest.Env and host process env,
// guest /usr/bin/env contains ONLY PATH, HOME=/work, LANG, LC_ALL, and workdir
// traversal (/work/../etc) is rejected before execution.
func TestL5_HostEnvScrubbingAndWorkdirTraversal(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l5-env-workdir"
	prepareLiveTask(t, env, taskID)

	const (
		hostInjectedOpenAI = "sk-proj-hostenv-00000000000000000000000000000000"
		hostInjectedGitHub = "ghp_HostEnvToken0000000000000000000000000"
	)

	t.Setenv("OPENAI_API_KEY", hostInjectedOpenAI)
	t.Setenv("GITHUB_TOKEN", hostInjectedGitHub)

	// 1. Direct credential boundary rejects forbidden env var names with sandbox.ErrCredentialLeak.
	if err := sandbox.ValidateNoCredentials([]string{
		"OPENAI_API_KEY=" + hostInjectedOpenAI,
		"GITHUB_TOKEN=" + hostInjectedGitHub,
	}); !errors.Is(err, sandbox.ErrCredentialLeak) {
		t.Fatalf("ValidateNoCredentials(OPENAI_API_KEY/GITHUB_TOKEN) err = %v, want sandbox.ErrCredentialLeak", err)
	}

	// 2. LimaRunner rejects secrets smuggled through allowlisted ExecRequest.Env keys before guest execution.
	for _, smuggled := range []map[string]string{
		{"CI": hostInjectedOpenAI},
		{"NODE_ENV": hostInjectedGitHub},
	} {
		_, smuggleErr := execLiveGuest(t, env, sandbox.ExecRequest{
			TaskID:  taskID,
			Command: []string{"/usr/bin/env"},
			Env:     smuggled,
		})
		if !errors.Is(smuggleErr, sandbox.ErrCredentialLeak) {
			t.Fatalf("Exec(smuggled secret) err = %v, want sandbox.ErrCredentialLeak", smuggleErr)
		}
		assertNoSecretText(t, "smuggled env error", smuggleErr.Error(), hostInjectedOpenAI, hostInjectedGitHub)
	}

	// 3. Even when host env AND ExecRequest.Env supply OPENAI_API_KEY / GITHUB_TOKEN,
	// LimaRunner scrubs non-allowlisted vars and factory-run executes `/usr/bin/env -i`
	// so guest env contains ONLY PATH, HOME=/work, LANG, LC_ALL.
	envRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/usr/bin/env"},
		Env: map[string]string{
			"OPENAI_API_KEY": hostInjectedOpenAI,
			"GITHUB_TOKEN":   hostInjectedGitHub,
		},
	})
	if err != nil || envRes.ExitCode != 0 {
		t.Fatalf("guest /usr/bin/env failed: exit=%d err=%v stderr=%q", envRes.ExitCode, err, envRes.Stderr)
	}

	assertNoSecretText(t, "guest env stdout", envRes.Stdout, hostInjectedOpenAI, hostInjectedGitHub)

	allowedGuestKeys := map[string]bool{
		"PATH":   true,
		"HOME":   true,
		"LANG":   true,
		"LC_ALL": true,
	}
	seenKeys := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(envRes.Stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed guest env line %q", line)
		}
		if !allowedGuestKeys[k] {
			t.Fatalf("unexpected environment variable leaked into guest: %q", k)
		}
		seenKeys[k] = v
	}
	if seenKeys["HOME"] != "/work" {
		t.Fatalf("guest HOME = %q, want /work", seenKeys["HOME"])
	}
	for reqKey := range allowedGuestKeys {
		if _, ok := seenKeys[reqKey]; !ok {
			t.Fatalf("guest env missing expected key %q (saw: %v)", reqKey, seenKeys)
		}
	}
	t.Logf("L5 verified clean guest env keys: PATH, HOME=%s, LANG=%s, LC_ALL=%s", seenKeys["HOME"], seenKeys["LANG"], seenKeys["LC_ALL"])

	// 4. Workdir traversal `/work/../etc` must be rejected by LimaRunner before execution.
	if _, wdErr := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Workdir: "/work/../etc",
		Command: []string{"pwd"},
	}); wdErr == nil {
		t.Fatal("expected Exec(Workdir=/work/../etc) to be rejected, got nil")
	}
	t.Logf("L5 verified: Workdir=/work/../etc rejected before guest execution")
}

// TestL6_EphemeralResetBetweenTasks covers SH0-11 / SMA-169 L6:
// Verifies task 1 writes /work/task1-residue.txt, Cleanup resets ephemeral state,
// and task 2 starts with zero cross-task residue.
func TestL6_EphemeralResetBetweenTasks(t *testing.T) {
	env := requireLiveLima(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Task 1: prepare, create residue file in /work, confirm it exists, then Cleanup.
	const task1 = "sh011-l6-task1"
	if _, err := env.runner.PrepareTask(ctx, sandbox.TaskPrepareRequest{TaskID: task1}); err != nil {
		t.Fatalf("PrepareTask(%s): %v", task1, err)
	}
	writeRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  task1,
		Command: []string{"/bin/sh", "-c", "echo task1-ephemeral-residue > /work/task1-residue.txt && test -f /work/task1-residue.txt"},
	})
	if err != nil || writeRes.ExitCode != 0 {
		_ = env.runner.Cleanup(ctx, task1)
		t.Fatalf("task1 residue creation failed: exit=%d err=%v stderr=%q", writeRes.ExitCode, err, writeRes.Stderr)
	}
	if err := env.runner.Cleanup(ctx, task1); err != nil {
		t.Fatalf("Cleanup(%s): %v", task1, err)
	}

	// Task 2: prepare and verify /work/task1-residue.txt does NOT exist.
	const task2 = "sh011-l6-task2"
	prepareLiveTask(t, env, task2)

	checkRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  task2,
		Command: []string{"/usr/bin/test", "!", "-e", "/work/task1-residue.txt"},
	})
	if err != nil || checkRes.ExitCode != 0 {
		t.Fatalf("cross-task residue persisted across Cleanup/PrepareTask: exit=%d err=%v stderr=%q",
			checkRes.ExitCode, err, checkRes.Stderr)
	}
	t.Logf("L6 verified: zero cross-task residue between %s and %s", task1, task2)
}

// TestL7_ProtectHomeAndPrivateTmpIsolation covers SH0-11 / SMA-169 L7:
// Verifies ProtectHome=yes (/root inaccessible), /work ownership (2000:2000),
// and PrivateTmp=yes (ephemeral /tmp does not persist across factory-run invocations).
func TestL7_ProtectHomeAndPrivateTmpIsolation(t *testing.T) {
	env := requireLiveLima(t)
	const taskID = "sh011-l7-systemd-hardening"
	prepareLiveTask(t, env, taskID)

	// 1. /work must be owned by UID/GID 2000 (factory-task).
	ownerRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"stat", "-c", "%u:%g", "/work"},
	})
	if err != nil || ownerRes.ExitCode != 0 {
		t.Fatalf("stat /work failed: exit=%d err=%v stderr=%q", ownerRes.ExitCode, err, ownerRes.Stderr)
	}
	if got := strings.TrimSpace(ownerRes.Stdout); got != "2000:2000" {
		t.Fatalf("/work owner = %q, want 2000:2000", got)
	}

	// 2. /root must be inaccessible under ProtectHome=yes.
	rootRes, rootErr := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"ls", "-la", "/root"},
	})
	assertGuestCommandDenied(t, "ls -la /root", rootRes, rootErr)

	// 3. PrivateTmp=yes: file written in /tmp during invocation 1 must NOT exist in invocation 2.
	tmpWriteRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/bin/sh", "-c", "echo ephemeral-tmp > /tmp/sh011-privtmp.txt && test -f /tmp/sh011-privtmp.txt"},
	})
	if err != nil || tmpWriteRes.ExitCode != 0 {
		t.Fatalf("write /tmp/sh011-privtmp.txt failed: exit=%d err=%v stderr=%q", tmpWriteRes.ExitCode, err, tmpWriteRes.Stderr)
	}
	tmpCheckRes, err := execLiveGuest(t, env, sandbox.ExecRequest{
		TaskID:  taskID,
		Command: []string{"/usr/bin/test", "!", "-e", "/tmp/sh011-privtmp.txt"},
	})
	if err != nil || tmpCheckRes.ExitCode != 0 {
		t.Fatalf("PrivateTmp isolation failed: /tmp/sh011-privtmp.txt persisted across Exec calls (exit=%d err=%v)", tmpCheckRes.ExitCode, err)
	}
	t.Logf("L7 verified: /work=2000:2000, /root denied (ProtectHome=yes), /tmp isolated (PrivateTmp=yes)")
}
