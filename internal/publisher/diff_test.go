package publisher

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/g-latam/fragua/internal/sandbox"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestPackageWorkspaceDiffDeterministicChangesAndDiffSHA(t *testing.T) {
	baseDir := t.TempDir()
	headDir := t.TempDir()

	writeTestFile(t, baseDir, "a.txt", "line1\nold line\nline3\n")
	writeTestFile(t, baseDir, "del.txt", "goodbye\n")
	writeTestFile(t, baseDir, "sub/same.txt", "unchanged\n")

	writeTestFile(t, headDir, "a.txt", "line1\nnew line\nline3\n")
	writeTestFile(t, headDir, "sub/same.txt", "unchanged\n")
	writeTestFile(t, headDir, "z/new.txt", "hello\nworld\n")

	pkg1, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff() unexpected error: %v", err)
	}

	if !reflect.DeepEqual(pkg1.Added, []string{"z/new.txt"}) {
		t.Errorf("Added = %v, want [z/new.txt]", pkg1.Added)
	}
	if !reflect.DeepEqual(pkg1.Modified, []string{"a.txt"}) {
		t.Errorf("Modified = %v, want [a.txt]", pkg1.Modified)
	}
	if !reflect.DeepEqual(pkg1.Deleted, []string{"del.txt"}) {
		t.Errorf("Deleted = %v, want [del.txt]", pkg1.Deleted)
	}

	if len(pkg1.Changes) != 3 {
		t.Fatalf("len(Changes) = %d, want 3", len(pkg1.Changes))
	}
	wantPaths := []string{"a.txt", "del.txt", "z/new.txt"}
	wantKinds := []FileChangeKind{ChangeModified, ChangeDeleted, ChangeAdded}
	for i := range wantPaths {
		if pkg1.Changes[i].Path != wantPaths[i] || pkg1.Changes[i].Kind != wantKinds[i] {
			t.Errorf("Changes[%d] = (%q, %q), want (%q, %q)",
				i, pkg1.Changes[i].Path, pkg1.Changes[i].Kind, wantPaths[i], wantKinds[i])
		}
	}

	for _, wantSubstr := range []string{
		"--- a/a.txt",
		"+++ b/a.txt",
		"-old line",
		"+new line",
		"--- a/del.txt",
		"+++ /dev/null",
		"-goodbye",
		"--- /dev/null",
		"+++ b/z/new.txt",
		"+hello",
		"+world",
	} {
		if !strings.Contains(pkg1.Patch, wantSubstr) {
			t.Errorf("Patch missing %q:\n%s", wantSubstr, pkg1.Patch)
		}
	}

	if len(pkg1.DiffSHA) != 64 {
		t.Errorf("DiffSHA length = %d, want 64 hex chars", len(pkg1.DiffSHA))
	}
	if err := pkg1.Artifact.Validate(); err != nil {
		t.Errorf("Artifact.Validate() error: %v", err)
	}
	if !pkg1.Artifact.Redacted {
		t.Errorf("Artifact.Redacted = false, want true")
	}
	if pkg1.Artifact.SHA256 != pkg1.DiffSHA {
		t.Errorf("Artifact.SHA256 = %q, want DiffSHA %q", pkg1.Artifact.SHA256, pkg1.DiffSHA)
	}
	if pkg1.Artifact.SizeBytes != int64(len(pkg1.Patch)) {
		t.Errorf("Artifact.SizeBytes = %d, want %d", pkg1.Artifact.SizeBytes, len(pkg1.Patch))
	}

	// Re-running on identical contents must yield identical DiffSHA and Patch.
	pkg2, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff() second run error: %v", err)
	}
	if pkg2.DiffSHA != pkg1.DiffSHA {
		t.Errorf("non-deterministic DiffSHA: %q vs %q", pkg1.DiffSHA, pkg2.DiffSHA)
	}
	if pkg2.Patch != pkg1.Patch {
		t.Errorf("non-deterministic Patch output")
	}

	// Changing one byte in headDir must change DiffSHA.
	writeTestFile(t, headDir, "a.txt", "line1\nnew line!\nline3\n")
	pkg3, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff() third run error: %v", err)
	}
	if pkg3.DiffSHA == pkg1.DiffSHA {
		t.Errorf("DiffSHA did not change after modifying file content")
	}
}

func TestPackageWorkspaceDiffRejectsUnsafeEntries(t *testing.T) {
	t.Run("rejects .env in head", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, ".env", "FOO=bar\n")

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects .env.production in base", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, baseDir, "config/.env.production", "APP=1\n")

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects .pem file", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "certs/server.pem", "dummy cert\n")

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects .key file", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "tls/app.key", "dummy key\n")

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects .ssh directory", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, ".ssh/known_hosts", "github.com\n")

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects symlink in head", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "real.txt", "ok\n")
		if err := os.Symlink("real.txt", filepath.Join(headDir, "link.txt")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects file exceeding MaxFileBytes", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "big.txt", strings.Repeat("a", 64))

		limits := sandbox.TransferLimits{MaxFileBytes: 32, MaxTotalBytes: 1024, MaxFiles: 10}
		_, err := PackageWorkspaceDiff(baseDir, headDir, limits)
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects total bytes exceeding MaxTotalBytes", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "f1.txt", strings.Repeat("a", 24))
		writeTestFile(t, headDir, "f2.txt", strings.Repeat("b", 24))

		limits := sandbox.TransferLimits{MaxFileBytes: 32, MaxTotalBytes: 40, MaxFiles: 10}
		_, err := PackageWorkspaceDiff(baseDir, headDir, limits)
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects file count exceeding MaxFiles", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, headDir, "f1.txt", "a")
		writeTestFile(t, headDir, "f2.txt", "b")
		writeTestFile(t, headDir, "f3.txt", "c")

		limits := sandbox.TransferLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxFiles: 2}
		_, err := PackageWorkspaceDiff(baseDir, headDir, limits)
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})

	t.Run("rejects non-directory path", func(t *testing.T) {
		dir := t.TempDir()
		filePath := filepath.Join(dir, "file.txt")
		if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, err := PackageWorkspaceDiff(filePath, t.TempDir(), sandbox.DefaultTransferLimits())
		if !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("error = %v, want sandbox.ErrTransferRejected", err)
		}
	})
}

func TestPackageWorkspaceDiffRejectsSecretsInDiff(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		line   string
	}{
		{
			name:   "github token",
			secret: "ghp_" + "0123456789abcdefABCDEF0123456789abcd",
			line:   `const tok = "ghp_` + `0123456789abcdefABCDEF0123456789abcd"`,
		},
		{
			name:   "openai key",
			secret: "sk-proj-" + "0123456789abcdefABCDEF0123456789",
			line:   `key := "sk-proj-` + `0123456789abcdefABCDEF0123456789"`,
		},
		{
			name:   "aws access key",
			secret: "AKIA" + "0123456789ABCDEF",
			line:   `awsKey = "AKIA` + `0123456789ABCDEF"`,
		},
		{
			name:   "pem private key header",
			secret: "-----BEGIN RSA PRIVATE KEY-----",
			line:   "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAt",
		},
		{
			name:   "bearer token",
			secret: "Bearer " + "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789",
			line:   `Authorization: Bearer ` + `AbCdEfGhIjKlMnOpQrStUvWxYz0123456789`,
		},
		{
			name:   "dotenv secret assignment",
			secret: "superSecretPassword9876",
			line:   "DATABASE_PASSWORD=superSecretPassword9876",
		},
		{
			name:   "linear api key",
			secret: "lin_api_" + "0123456789abcdefABCDEF",
			line:   `linear = "lin_api_` + `0123456789abcdefABCDEF"`,
		},
		{
			name:   "url credentials",
			secret: "user:topsecretpass123",
			line:   "https://user:topsecretpass123@example.com/org/repo.git",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseDir := t.TempDir()
			headDir := t.TempDir()
			writeTestFile(t, baseDir, "src/config.go", "package src\n")
			writeTestFile(t, headDir, "src/config.go", "package src\n// "+tc.line+"\n")

			_, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
			if !errors.Is(err, ErrSecretInDiff) {
				t.Fatalf("PackageWorkspaceDiff() error = %v, want ErrSecretInDiff", err)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error message leaked secret material: %q", err.Error())
			}
		})
	}
}

func TestPackageWorkspaceDiffEmptyAndBinary(t *testing.T) {
	t.Run("identical workspaces produce empty change list and valid artifact", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, baseDir, "main.go", "package main\n")
		writeTestFile(t, headDir, "main.go", "package main\n")

		pkg, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(pkg.Changes) != 0 || len(pkg.Added) != 0 || len(pkg.Modified) != 0 || len(pkg.Deleted) != 0 {
			t.Errorf("expected zero changes, got %+v", pkg)
		}
		if len(pkg.DiffSHA) != 64 {
			t.Errorf("DiffSHA len = %d, want 64", len(pkg.DiffSHA))
		}
		if err := pkg.Artifact.Validate(); err != nil {
			t.Errorf("Artifact.Validate() error: %v", err)
		}
	})

	t.Run("binary file change is recorded deterministically", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		writeTestFile(t, baseDir, "bin/data.bin", "abc\x00def")
		writeTestFile(t, headDir, "bin/data.bin", "abc\x00xyz")

		pkg, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(pkg.Changes) != 1 || pkg.Changes[0].Kind != ChangeModified {
			t.Fatalf("Changes = %+v, want 1 modified change", pkg.Changes)
		}
		if !strings.Contains(pkg.Patch, "Binary files a/bin/data.bin and b/bin/data.bin differ") {
			t.Errorf("Patch missing binary marker:\n%s", pkg.Patch)
		}
	})
}

func TestScanDiffForSecrets(t *testing.T) {
	cleanDiff := "--- a/app.go\n+++ b/app.go\n@@ -1,1 +1,1 @@\n-var x = 1\n+var x = 2\n"
	if err := ScanDiffForSecrets(cleanDiff); err != nil {
		t.Fatalf("ScanDiffForSecrets(clean) unexpected error: %v", err)
	}

	secret := "superSecretTokenValue12345"
	dirtyDiff := "--- a/app.env.example\n+++ b/app.env.example\n@@ -0,0 +1,1 @@\n+API_SECRET=" + secret + "\n"
	err := ScanDiffForSecrets(dirtyDiff)
	if !errors.Is(err, ErrSecretInDiff) {
		t.Fatalf("ScanDiffForSecrets(dirty) error = %v, want ErrSecretInDiff", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("ScanDiffForSecrets leaked raw secret in error: %q", err.Error())
	}
}
