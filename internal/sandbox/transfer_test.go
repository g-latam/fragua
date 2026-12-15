package sandbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateTransferEntry_AcceptsSafeFiles(t *testing.T) {
	limits := DefaultTransferLimits()
	valid := []TransferEntry{
		{RelPath: "README.md", Size: 128},
		{RelPath: "src/index.ts", Size: 2048},
		{RelPath: "internal/sandbox/policy.go", Size: 4096},
		{RelPath: "config/env.example", Size: 64},
	}

	for _, entry := range valid {
		if err := ValidateTransferEntry(entry, limits); err != nil {
			t.Fatalf("expected %q to pass validation, got: %v", entry.RelPath, err)
		}
	}
}

func TestValidateTransferEntry_RejectsUnsafeEntries(t *testing.T) {
	limits := TransferLimits{
		MaxFileBytes:  1024,
		MaxTotalBytes: 4096,
		MaxFiles:      10,
		AllowSymlinks: false,
	}

	cases := []struct {
		name   string
		entry  TransferEntry
		limits TransferLimits
	}{
		{"empty path", TransferEntry{RelPath: "", Size: 10}, limits},
		{"dot path", TransferEntry{RelPath: ".", Size: 10}, limits},
		{"parent traversal", TransferEntry{RelPath: "../etc/passwd", Size: 10}, limits},
		{"nested traversal", TransferEntry{RelPath: "src/../../outside.txt", Size: 10}, limits},
		{"backslash traversal", TransferEntry{RelPath: `src\..\..\outside.txt`, Size: 10}, limits},
		{"absolute unix path", TransferEntry{RelPath: "/etc/passwd", Size: 10}, limits},
		{"absolute backslash path", TransferEntry{RelPath: `\etc\passwd`, Size: 10}, limits},
		{"nul byte in path", TransferEntry{RelPath: "src/a\x00b.txt", Size: 10}, limits},
		{"symlink disallowed by default", TransferEntry{RelPath: "src/link", IsSymlink: true, LinkTarget: "index.ts"}, limits},
		{
			"symlink escaping root even when allowed",
			TransferEntry{RelPath: "src/link", IsSymlink: true, LinkTarget: "../../etc/passwd"},
			TransferLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, AllowSymlinks: true},
		},
		{
			"symlink absolute target even when allowed",
			TransferEntry{RelPath: "src/link", IsSymlink: true, LinkTarget: "/etc/passwd"},
			TransferLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, AllowSymlinks: true},
		},
		{"secret .env", TransferEntry{RelPath: ".env", Size: 32}, limits},
		{"secret nested .env.local", TransferEntry{RelPath: "app/.env.local", Size: 32}, limits},
		{"secret .env.production", TransferEntry{RelPath: ".env.production", Size: 32}, limits},
		{"secret pem file", TransferEntry{RelPath: "certs/server.pem", Size: 32}, limits},
		{"secret key file", TransferEntry{RelPath: "certs/private.key", Size: 32}, limits},
		{"secret id_rsa", TransferEntry{RelPath: "keys/id_rsa", Size: 32}, limits},
		{"secret id_rsa.pub", TransferEntry{RelPath: "keys/id_rsa.pub", Size: 32}, limits},
		{"secret id_ed25519", TransferEntry{RelPath: "id_ed25519", Size: 32}, limits},
		{"secret .npmrc", TransferEntry{RelPath: ".npmrc", Size: 32}, limits},
		{"secret .netrc", TransferEntry{RelPath: ".netrc", Size: 32}, limits},
		{"secret .ssh dir", TransferEntry{RelPath: ".ssh/config", Size: 32}, limits},
		{"secret .aws credentials", TransferEntry{RelPath: ".aws/credentials", Size: 32}, limits},
		{"oversized single file", TransferEntry{RelPath: "big.bin", Size: 1025}, limits},
		{"negative file size", TransferEntry{RelPath: "neg.bin", Size: -1}, limits},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTransferEntry(tc.entry, tc.limits)
			if err == nil {
				t.Fatalf("expected error for %s (%+v), got nil", tc.name, tc.entry)
			}
			if !errors.Is(err, ErrTransferRejected) {
				t.Fatalf("expected ErrTransferRejected, got: %v", err)
			}
		})
	}
}

func TestValidateTransferEntry_AllowsInRootSymlinkWhenExplicitlyEnabled(t *testing.T) {
	limits := TransferLimits{
		MaxFileBytes:  1024,
		MaxTotalBytes: 4096,
		AllowSymlinks: true,
	}
	entry := TransferEntry{
		RelPath:    "src/alias.ts",
		IsSymlink:  true,
		LinkTarget: "./index.ts",
	}
	if err := ValidateTransferEntry(entry, limits); err != nil {
		t.Fatalf("expected in-root symlink to pass when AllowSymlinks=true, got: %v", err)
	}
}

func TestCopyWorkspaceSafe_CopiesValidTree(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.MkdirAll(filepath.Join(src, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("# fragua\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "src", "main.ts"), []byte("export const x = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := CopyWorkspaceSafe(src, dst, DefaultTransferLimits())
	if err != nil {
		t.Fatalf("CopyWorkspaceSafe failed: %v", err)
	}
	if summary.FilesCopied != 2 {
		t.Fatalf("expected 2 files copied, got %d", summary.FilesCopied)
	}
	if summary.TotalBytes != int64(len("# fragua\n")+len("export const x = 1;\n")) {
		t.Fatalf("unexpected TotalBytes: %d", summary.TotalBytes)
	}

	got, err := os.ReadFile(filepath.Join(dst, "src", "main.ts"))
	if err != nil {
		t.Fatalf("failed to read copied file: %v", err)
	}
	if string(got) != "export const x = 1;\n" {
		t.Fatalf("copied content mismatch: %q", string(got))
	}
}

func TestCopyWorkspaceSafe_RejectsSecretFile(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.WriteFile(filepath.Join(src, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".env"), []byte("SECRET=123"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := CopyWorkspaceSafe(src, dst, DefaultTransferLimits())
	if err == nil {
		t.Fatal("expected error when workspace contains .env, got nil")
	}
	if !errors.Is(err, ErrTransferRejected) {
		t.Fatalf("expected ErrTransferRejected, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dst, ".env")); !os.IsNotExist(statErr) {
		t.Fatal(".env must never be copied into destination")
	}
}

func TestCopyWorkspaceSafe_RejectsSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	dst := t.TempDir()
	if err := os.Symlink(outsideSecret, filepath.Join(src, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	// Rejected when symlinks disallowed.
	if _, err := CopyWorkspaceSafe(src, dst, DefaultTransferLimits()); !errors.Is(err, ErrTransferRejected) {
		t.Fatalf("expected ErrTransferRejected with AllowSymlinks=false, got: %v", err)
	}

	// Still rejected even when AllowSymlinks=true because symlink escapes root.
	limits := DefaultTransferLimits()
	limits.AllowSymlinks = true
	if _, err := CopyWorkspaceSafe(src, dst, limits); !errors.Is(err, ErrTransferRejected) {
		t.Fatalf("expected ErrTransferRejected for escaping symlink even with AllowSymlinks=true, got: %v", err)
	}
}

func TestCopyWorkspaceSafe_RejectsOversizedSingleAndTotalPayload(t *testing.T) {
	t.Run("oversized single file", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "large.txt"), bytes.Repeat([]byte("a"), 200), 0o644); err != nil {
			t.Fatal(err)
		}
		limits := TransferLimits{MaxFileBytes: 100, MaxTotalBytes: 1000, MaxFiles: 10}
		if _, err := CopyWorkspaceSafe(src, dst, limits); !errors.Is(err, ErrTransferRejected) {
			t.Fatalf("expected ErrTransferRejected for oversized single file, got: %v", err)
		}
	})

	t.Run("oversized total bytes", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if err := os.WriteFile(filepath.Join(src, name), bytes.Repeat([]byte("x"), 60), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		limits := TransferLimits{MaxFileBytes: 100, MaxTotalBytes: 150, MaxFiles: 10}
		if _, err := CopyWorkspaceSafe(src, dst, limits); !errors.Is(err, ErrTransferRejected) {
			t.Fatalf("expected ErrTransferRejected for oversized total transfer, got: %v", err)
		}
	})

	t.Run("max files exceeded", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if err := os.WriteFile(filepath.Join(src, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		limits := TransferLimits{MaxFileBytes: 100, MaxTotalBytes: 1000, MaxFiles: 2}
		if _, err := CopyWorkspaceSafe(src, dst, limits); !errors.Is(err, ErrTransferRejected) {
			t.Fatalf("expected ErrTransferRejected for max files exceeded, got: %v", err)
		}
	})
}
