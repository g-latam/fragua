package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateLimaManifest_ActualFactoryYAML(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	if err := ValidateLimaManifestFile(manifestPath); err != nil {
		t.Fatalf("expected infra/lima/factory.yaml to pass validation, got: %v", err)
	}
}

func TestValidateLimaManifestFile_NotFound(t *testing.T) {
	if err := ValidateLimaManifestFile(filepath.Join("..", "..", "infra", "lima", "does-not-exist.yaml")); err == nil {
		t.Fatal("expected error for missing manifest file, got nil")
	}
}

func baseValidManifest() string {
	return `minimumLimaVersion: "2.0.0"
vmType: "vz"
os: "Linux"
arch: "aarch64"
cpus: 4
memory: "6GiB"
disk: "40GiB"
images:
  - location: "https://cloud-images.ubuntu.com/releases/noble/release-20260615/ubuntu-24.04-server-cloudimg-arm64.img"
    arch: "aarch64"
    digest: "sha256:cafa1a965b591b7c4184b484ffd8e625981a79d48f9b4ae8a4adf7b4c5ade927"
mounts: []
ssh:
  loadDotSSHPubKeys: false
  forwardAgent: false
  forwardX11: false
containerd:
  system: false
  user: false
propagateProxyEnv: false
nestedVirtualization: false
vmOpts:
  vz:
    rosetta:
      enabled: false
      binfmt: false
`
}

func TestValidateLimaManifest_ValidBaseAndLowerLimits(t *testing.T) {
	if err := ValidateLimaManifest([]byte(baseValidManifest())); err != nil {
		t.Fatalf("expected base manifest to pass, got: %v", err)
	}

	smaller := strings.Replace(baseValidManifest(), "cpus: 4", "cpus: 2", 1)
	smaller = strings.Replace(smaller, `memory: "6GiB"`, `memory: "4096MiB"`, 1)
	smaller = strings.Replace(smaller, `disk: "40GiB"`, `disk: "20GiB"`, 1)
	if err := ValidateLimaManifest([]byte(smaller)); err != nil {
		t.Fatalf("expected manifest below limits to pass, got: %v", err)
	}
}

func TestValidateLimaManifest_RejectsInsecureMutations(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(string) string
		wantError string
	}{
		{
			name:      "empty manifest",
			mutate:    func(string) string { return "" },
			wantError: "vmType",
		},
		{
			name: "vmType qemu rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `vmType: "vz"`, `vmType: "qemu"`, 1)
			},
			wantError: "vmType",
		},
		{
			name: "missing vmType rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `vmType: "vz"`+"\n", "", 1)
			},
			wantError: "vmType",
		},
		{
			name: "arch x86_64 rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `arch: "aarch64"`, `arch: "x86_64"`, 1)
			},
			wantError: "arch",
		},
		{
			name: "cpus exceeds 4 rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "cpus: 4", "cpus: 6", 1)
			},
			wantError: "cpus",
		},
		{
			name: "cpus zero rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "cpus: 4", "cpus: 0", 1)
			},
			wantError: "cpus",
		},
		{
			name: "memory exceeds 6GiB rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `memory: "6GiB"`, `memory: "8GiB"`, 1)
			},
			wantError: "memory",
		},
		{
			name: "memory exceeds 6GiB in MiB rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `memory: "6GiB"`, `memory: "6145MiB"`, 1)
			},
			wantError: "memory",
		},
		{
			name: "memory invalid format rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `memory: "6GiB"`, `memory: "lots"`, 1)
			},
			wantError: "memory",
		},
		{
			name: "disk exceeds 40GiB rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `disk: "40GiB"`, `disk: "50GiB"`, 1)
			},
			wantError: "disk",
		},
		{
			name: "mounts with host home block item rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "mounts: []", "mounts:\n  - location: \"~\"\n    writable: false", 1)
			},
			wantError: "mounts",
		},
		{
			name: "mounts inline non-empty rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "mounts: []", `mounts: [{location: "/tmp"}]`, 1)
			},
			wantError: "mounts",
		},
		{
			name: "missing mounts rejected (fail closed)",
			mutate: func(s string) string {
				return strings.Replace(s, "mounts: []\n", "", 1)
			},
			wantError: "mounts",
		},
		{
			name: "ssh forwardAgent true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "forwardAgent: false", "forwardAgent: true", 1)
			},
			wantError: "forwardAgent",
		},
		{
			name: "ssh loadDotSSHPubKeys true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "loadDotSSHPubKeys: false", "loadDotSSHPubKeys: true", 1)
			},
			wantError: "loadDotSSHPubKeys",
		},
		{
			name: "ssh forwardX11 true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "forwardX11: false", "forwardX11: true", 1)
			},
			wantError: "forwardX11",
		},
		{
			name: "missing ssh forwardAgent rejected (fail closed)",
			mutate: func(s string) string {
				return strings.Replace(s, "  forwardAgent: false\n", "", 1)
			},
			wantError: "forwardAgent",
		},
		{
			name: "containerd system true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "  system: false", "  system: true", 1)
			},
			wantError: "containerd.system",
		},
		{
			name: "containerd user true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "  user: false", "  user: true", 1)
			},
			wantError: "containerd.user",
		},
		{
			name: "missing containerd block rejected (fail closed)",
			mutate: func(s string) string {
				return strings.Replace(s, "containerd:\n  system: false\n  user: false\n", "", 1)
			},
			wantError: "containerd",
		},
		{
			name: "docker block present rejected",
			mutate: func(s string) string {
				return s + "\ndocker:\n  enabled: true\n"
			},
			wantError: "docker",
		},
		{
			name: "docker socket reference rejected",
			mutate: func(s string) string {
				return s + "\nportForwards:\n  - guestSocket: \"/var/run/docker.sock\"\n"
			},
			wantError: "docker",
		},
		{
			name: "deprecated top-level rosetta block rejected even if disabled",
			mutate: func(s string) string {
				return s + "\nrosetta:\n  enabled: false\n  binfmt: false\n"
			},
			wantError: "rosetta",
		},
		{
			name: "vmOpts.vz.rosetta.enabled true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "enabled: false", "enabled: true", 1)
			},
			wantError: "rosetta",
		},
		{
			name: "propagateProxyEnv true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "propagateProxyEnv: false", "propagateProxyEnv: true", 1)
			},
			wantError: "propagateProxyEnv",
		},
		{
			name: "nestedVirtualization true rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "nestedVirtualization: false", "nestedVirtualization: true", 1)
			},
			wantError: "nestedVirtualization",
		},
		{
			name: "image missing digest rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `    digest: "sha256:cafa1a965b591b7c4184b484ffd8e625981a79d48f9b4ae8a4adf7b4c5ade927"`+"\n", "", 1)
			},
			wantError: "digest",
		},
		{
			name: "image invalid digest rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "sha256:cafa1a965b591b7c4184b484ffd8e625981a79d48f9b4ae8a4adf7b4c5ade927", "sha256:not-a-valid-hex-digest", 1)
			},
			wantError: "digest",
		},
		{
			name: "image non-https location rejected",
			mutate: func(s string) string {
				return strings.Replace(s, "https://cloud-images.ubuntu.com", "http://cloud-images.ubuntu.com", 1)
			},
			wantError: "https",
		},
		{
			name: "image wrong arch rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `    arch: "aarch64"`, `    arch: "x86_64"`, 1)
			},
			wantError: "image",
		},
		{
			name: "no images rejected",
			mutate: func(s string) string {
				return strings.Replace(s, `images:
  - location: "https://cloud-images.ubuntu.com/releases/noble/release-20260615/ubuntu-24.04-server-cloudimg-arm64.img"
    arch: "aarch64"
    digest: "sha256:cafa1a965b591b7c4184b484ffd8e625981a79d48f9b4ae8a4adf7b4c5ade927"`, "images: []", 1)
			},
			wantError: "images",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(baseValidManifest())
			err := ValidateLimaManifest([]byte(mutated))
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantError)) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantError, err)
			}
		})
	}
}

func TestFactoryYAML_HardenedNftablesAndWorkdirTraversal(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read factory.yaml: %v", err)
	}
	content := string(raw)
	if strings.Contains(content, `oifname != "lo"`) {
		t.Fatal("nftables rule must deny UID 2000 loopback egress as well (do not exclude oifname != \"lo\")")
	}
	if !strings.Contains(content, "meta skuid 2000 counter drop") {
		t.Fatal("expected nftables rule `meta skuid 2000 counter drop` in factory.yaml")
	}
	if !strings.Contains(content, `*"/.."|*"/.."/*`) {
		t.Fatal("expected factory-run in factory.yaml to reject '..' traversal segments in FRAGUA_WORKDIR")
	}
}

func TestFactoryCtl_UnsetHomeAndWorkdirTraversal(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "infra", "lima", "factoryctl")
	limaHome := filepath.Join(t.TempDir(), "lima-state")

	// 1. Minimal environment without HOME (as passed by LimaRunner.baseControllerEnv) must not crash under set -u.
	helpCmd := exec.Command(scriptPath, "help")
	helpCmd.Env = []string{
		"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
		"FRAGUA_LIMA_HOME=" + limaHome,
	}
	if out, err := helpCmd.CombinedOutput(); err != nil {
		t.Fatalf("factoryctl help failed with HOME unset: %v (output=%s)", err, string(out))
	}

	// 2. Traversal path inside /work must be rejected before invoking limactl.
	fakeBin := t.TempDir()
	fakeLima := filepath.Join(fakeBin, "limactl")
	if err := os.WriteFile(fakeLima, []byte("#!/usr/bin/env bash\necho SHOULD_NOT_RUN >&2\nexit 99\n"), 0o755); err != nil {
		t.Fatalf("write fake limactl: %v", err)
	}

	execCmd := exec.Command(scriptPath, "exec-task", "--", "id")
	execCmd.Env = []string{
		"PATH=" + fakeBin + ":/usr/bin:/bin",
		"FRAGUA_LIMA_HOME=" + limaHome,
		"FRAGUA_WORKDIR=/work/../etc",
	}
	out, err := execCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected factoryctl exec-task to reject traversal FRAGUA_WORKDIR, output=%s", string(out))
	}
	if strings.Contains(string(out), "SHOULD_NOT_RUN") {
		t.Fatalf("factoryctl invoked limactl despite traversal FRAGUA_WORKDIR: %s", string(out))
	}
	if !strings.Contains(string(out), "traversal") && !strings.Contains(string(out), "FRAGUA_WORKDIR") {
		t.Fatalf("expected traversal/workdir rejection error, got: %s", string(out))
	}

	// 3. When HOME is unset, factoryctl must synthesize an isolated controller HOME
	// inside FRAGUA_LIMA_HOME before invoking limactl (limactl v2 panics if $HOME is unset).
	probeBin := t.TempDir()
	probeLima := filepath.Join(probeBin, "limactl")
	probeScript := "#!/usr/bin/env bash\necho \"HOME=${HOME:-UNSET}\"\necho \"LIMA_HOME=${LIMA_HOME:-UNSET}\"\n"
	if err := os.WriteFile(probeLima, []byte(probeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	valCmd := exec.Command(scriptPath, "validate")
	valCmd.Env = []string{
		"PATH=" + probeBin + ":/usr/bin:/bin",
		"FRAGUA_LIMA_HOME=" + limaHome,
		"FRAGUA_LIMA_TEMPLATE=" + filepath.Join("..", "..", "infra", "lima", "factory.yaml"),
	}
	valOut, err := valCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("factoryctl validate failed with HOME unset: %v (output=%s)", err, string(valOut))
	}
	wantHome := "HOME=" + filepath.Join(limaHome, "_fragua_home")
	if !strings.Contains(string(valOut), wantHome) {
		t.Fatalf("expected isolated controller HOME %q in limactl env, got:\n%s", wantHome, string(valOut))
	}
}
