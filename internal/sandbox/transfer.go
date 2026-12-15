package sandbox

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	DefaultMaxFileBytes  int64 = 5 << 20  // 5 MiB per file
	DefaultMaxTotalBytes int64 = 50 << 20 // 50 MiB total workspace snapshot
	DefaultMaxFiles      int   = 5000
)

// ErrTransferRejected indicates that a workspace snapshot or diff entry violated
// path, symlink, secret-filename, or size boundary limits.
var ErrTransferRejected = errors.New("sandbox transfer rejected")

// TransferLimits bounds workspace snapshot and diff transfer operations.
type TransferLimits struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxFiles      int
	AllowSymlinks bool
}

// DefaultTransferLimits returns fail-closed default transfer limits.
func DefaultTransferLimits() TransferLimits {
	return TransferLimits{
		MaxFileBytes:  DefaultMaxFileBytes,
		MaxTotalBytes: DefaultMaxTotalBytes,
		MaxFiles:      DefaultMaxFiles,
		AllowSymlinks: false,
	}
}

func (l TransferLimits) withDefaults() TransferLimits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxFiles
	}
	return l
}

// TransferEntry describes a candidate file or symlink crossing the host/guest boundary.
type TransferEntry struct {
	RelPath    string
	Size       int64
	IsSymlink  bool
	LinkTarget string
}

// TransferSummary reports the files and bytes transferred by CopyWorkspaceSafe.
type TransferSummary struct {
	FilesCopied int
	TotalBytes  int64
}

var forbiddenDirSegments = map[string]bool{
	".aws":   true,
	".gnupg": true,
	".kube":  true,
	".ssh":   true,
}

var forbiddenExactFiles = map[string]bool{
	".env":             true,
	".netrc":           true,
	".npmrc":           true,
	".pypirc":          true,
	"credentials.json": true,
	"id_dsa":           true,
	"id_ecdsa":         true,
	"id_ed25519":       true,
	"id_rsa":           true,
}

var forbiddenFilePrefixes = []string{
	".env.",
	"id_dsa.",
	"id_ecdsa.",
	"id_ed25519.",
	"id_rsa.",
}

var forbiddenFileExtensions = []string{
	".jks",
	".kdbx",
	".key",
	".p12",
	".pem",
	".pfx",
}

// ValidateTransferEntry checks a single workspace entry against path-traversal,
// absolute-path, symlink-escape, secret-filename, and file-size rules.
func ValidateTransferEntry(entry TransferEntry, limits TransferLimits) error {
	limits = limits.withDefaults()

	cleanRel, err := validateRelativeTransferPath(entry.RelPath)
	if err != nil {
		return err
	}

	if err := checkForbiddenPathSegments(cleanRel); err != nil {
		return err
	}

	if entry.IsSymlink {
		if !limits.AllowSymlinks {
			return fmt.Errorf("%w: symlinks are disallowed (%q)", ErrTransferRejected, entry.RelPath)
		}
		if err := validateSymlinkTarget(cleanRel, entry.LinkTarget); err != nil {
			return err
		}
		return nil
	}

	if entry.Size < 0 {
		return fmt.Errorf("%w: negative size for %q", ErrTransferRejected, entry.RelPath)
	}
	if entry.Size > limits.MaxFileBytes {
		return fmt.Errorf("%w: file %q exceeds max file size (%d > %d)", ErrTransferRejected, entry.RelPath, entry.Size, limits.MaxFileBytes)
	}

	return nil
}

// CopyWorkspaceSafe copies files from srcRoot to dstRoot while enforcing all
// ValidateTransferEntry rules plus aggregate file-count and total-byte caps.
func CopyWorkspaceSafe(srcRoot, dstRoot string, limits TransferLimits) (TransferSummary, error) {
	limits = limits.withDefaults()

	var summary TransferSummary

	srcInfo, err := os.Stat(srcRoot)
	if err != nil {
		return summary, fmt.Errorf("stat source workspace %q: %w", srcRoot, err)
	}
	if !srcInfo.IsDir() {
		return summary, fmt.Errorf("%w: source %q is not a directory", ErrTransferRejected, srcRoot)
	}

	srcCanon, err := filepath.EvalSymlinks(srcRoot)
	if err != nil {
		return summary, fmt.Errorf("resolve source workspace %q: %w", srcRoot, err)
	}

	if err := os.MkdirAll(dstRoot, 0o750); err != nil {
		return summary, fmt.Errorf("create destination workspace %q: %w", dstRoot, err)
	}
	dstCanon, err := filepath.EvalSymlinks(dstRoot)
	if err != nil {
		return summary, fmt.Errorf("resolve destination workspace %q: %w", dstRoot, err)
	}

	walkErr := filepath.WalkDir(srcCanon, func(currentPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if currentPath == srcCanon {
			return nil
		}

		relOS, err := filepath.Rel(srcCanon, currentPath)
		if err != nil {
			return fmt.Errorf("%w: compute relative path: %v", ErrTransferRejected, err)
		}
		relSlash := filepath.ToSlash(relOS)

		mode := d.Type()
		if mode&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(currentPath)
			if readErr != nil {
				return fmt.Errorf("%w: read symlink %q: %v", ErrTransferRejected, relSlash, readErr)
			}
			entry := TransferEntry{
				RelPath:    relSlash,
				IsSymlink:  true,
				LinkTarget: filepath.ToSlash(target),
			}
			if valErr := ValidateTransferEntry(entry, limits); valErr != nil {
				return valErr
			}

			// Double-check resolved symlink target stays within srcCanon.
			resolved, evalErr := filepath.EvalSymlinks(currentPath)
			if evalErr != nil || !isWithinRoot(srcCanon, resolved) {
				return fmt.Errorf("%w: symlink %q escapes source root", ErrTransferRejected, relSlash)
			}

			dstPath, joinErr := safeJoinWithinRoot(dstCanon, relOS)
			if joinErr != nil {
				return joinErr
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
				return err
			}
			return os.Symlink(target, dstPath)
		}

		if d.IsDir() {
			cleanRel, valErr := validateRelativeTransferPath(relSlash)
			if valErr != nil {
				return valErr
			}
			if valErr := checkForbiddenPathSegments(cleanRel); valErr != nil {
				return valErr
			}
			dstPath, joinErr := safeJoinWithinRoot(dstCanon, relOS)
			if joinErr != nil {
				return joinErr
			}
			return os.MkdirAll(dstPath, 0o750)
		}

		if !mode.IsRegular() {
			return fmt.Errorf("%w: non-regular file %q is not permitted", ErrTransferRejected, relSlash)
		}

		info, statErr := os.Lstat(currentPath)
		if statErr != nil {
			return statErr
		}

		entry := TransferEntry{
			RelPath: relSlash,
			Size:    info.Size(),
		}
		if valErr := ValidateTransferEntry(entry, limits); valErr != nil {
			return valErr
		}

		if summary.FilesCopied+1 > limits.MaxFiles {
			return fmt.Errorf("%w: file count exceeds limit (%d)", ErrTransferRejected, limits.MaxFiles)
		}
		if summary.TotalBytes+info.Size() > limits.MaxTotalBytes {
			return fmt.Errorf("%w: total transfer bytes exceed limit (%d)", ErrTransferRejected, limits.MaxTotalBytes)
		}

		dstPath, joinErr := safeJoinWithinRoot(dstCanon, relOS)
		if joinErr != nil {
			return joinErr
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
			return err
		}

		remainingTotal := limits.MaxTotalBytes - summary.TotalBytes
		maxWrite := min(limits.MaxFileBytes, remainingTotal)
		written, copyErr := copyRegularFileBounded(currentPath, dstPath, info.Mode().Perm(), maxWrite)
		if copyErr != nil {
			return copyErr
		}

		summary.FilesCopied++
		summary.TotalBytes += written
		return nil
	})
	if walkErr != nil {
		return summary, walkErr
	}

	return summary, nil
}

func validateRelativeTransferPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: empty path", ErrTransferRejected)
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("%w: path contains NUL byte", ErrTransferRejected)
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", fmt.Errorf("%w: absolute path %q is forbidden", ErrTransferRejected, raw)
	}
	if len(raw) >= 2 && raw[1] == ':' {
		return "", fmt.Errorf("%w: drive-qualified path %q is forbidden", ErrTransferRejected, raw)
	}

	normalized := strings.ReplaceAll(raw, `\`, "/")
	segments := strings.Split(normalized, "/")
	for _, seg := range segments {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal in %q", ErrTransferRejected, raw)
		}
	}

	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: invalid relative path %q", ErrTransferRejected, raw)
	}
	return cleaned, nil
}

func checkForbiddenPathSegments(cleanRel string) error {
	segments := strings.Split(cleanRel, "/")
	for _, seg := range segments {
		lower := strings.ToLower(seg)
		if forbiddenDirSegments[lower] {
			return fmt.Errorf("%w: forbidden sensitive directory %q in %q", ErrTransferRejected, seg, cleanRel)
		}
	}

	base := strings.ToLower(segments[len(segments)-1])
	if forbiddenExactFiles[base] {
		return fmt.Errorf("%w: forbidden secret filename %q", ErrTransferRejected, cleanRel)
	}
	for _, prefix := range forbiddenFilePrefixes {
		if strings.HasPrefix(base, prefix) {
			return fmt.Errorf("%w: forbidden secret filename %q", ErrTransferRejected, cleanRel)
		}
	}
	for _, ext := range forbiddenFileExtensions {
		if strings.HasSuffix(base, ext) {
			return fmt.Errorf("%w: forbidden secret extension in %q", ErrTransferRejected, cleanRel)
		}
	}
	return nil
}

func validateSymlinkTarget(cleanRel, target string) error {
	if target == "" {
		return fmt.Errorf("%w: empty symlink target for %q", ErrTransferRejected, cleanRel)
	}
	if strings.ContainsRune(target, '\x00') {
		return fmt.Errorf("%w: symlink target contains NUL byte", ErrTransferRejected)
	}
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) || (len(target) >= 2 && target[1] == ':') {
		return fmt.Errorf("%w: absolute symlink target %q escapes root", ErrTransferRejected, target)
	}

	normTarget := strings.ReplaceAll(target, `\`, "/")
	parent := path.Dir(cleanRel)
	joined := path.Clean(path.Join(parent, normTarget))
	if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return fmt.Errorf("%w: symlink %q -> %q escapes workspace root", ErrTransferRejected, cleanRel, target)
	}
	return checkForbiddenPathSegments(joined)
}

func isWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func safeJoinWithinRoot(root, relOS string) (string, error) {
	joined := filepath.Join(root, relOS)
	if !isWithinRoot(root, joined) {
		return "", fmt.Errorf("%w: destination path escapes root", ErrTransferRejected)
	}
	return joined, nil
}

func copyRegularFileBounded(srcPath, dstPath string, perm fs.FileMode, maxBytes int64) (int64, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	// Preserve safe non-setuid/setgid permissions.
	safePerm := perm & 0o755
	if safePerm == 0 {
		safePerm = 0o644
	}

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safePerm)
	if err != nil {
		return 0, err
	}

	n, copyErr := io.Copy(out, io.LimitReader(in, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return 0, closeErr
	}
	if n > maxBytes {
		_ = os.Remove(dstPath)
		return 0, fmt.Errorf("%w: file grew beyond limit while copying (%d > %d)", ErrTransferRejected, n, maxBytes)
	}
	return n, nil
}
