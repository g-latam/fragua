package publisher

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

// ErrSecretInDiff is returned whenever a diff payload, file change, or PR metadata
// contains accidental secret material. Error messages never include the raw secret.
var ErrSecretInDiff = errors.New("publisher: secret detected in diff or publication payload")

// FileChangeKind classifies a file difference between baseDir and headDir.
type FileChangeKind string

const (
	ChangeAdded    FileChangeKind = "added"
	ChangeModified FileChangeKind = "modified"
	ChangeDeleted  FileChangeKind = "deleted"
)

// FileChange describes a single deterministic file change between base and head trees.
type FileChange struct {
	Path        string         `json:"path"`
	Kind        FileChangeKind `json:"kind"`
	BaseSHA256  string         `json:"base_sha256,omitempty"`
	HeadSHA256  string         `json:"head_sha256,omitempty"`
	BaseSize    int64          `json:"base_size"`
	HeadSize    int64          `json:"head_size"`
	Binary      bool           `json:"binary,omitempty"`
	UnifiedDiff string         `json:"unified_diff"`
}

// DiffPackage holds a validated, deterministic workspace diff and its redacted artifact metadata.
type DiffPackage struct {
	Changes    []FileChange   `json:"changes"`
	Added      []string       `json:"added,omitempty"`
	Modified   []string       `json:"modified,omitempty"`
	Deleted    []string       `json:"deleted,omitempty"`
	Patch      string         `json:"patch"`
	DiffSHA    string         `json:"diff_sha"`
	TotalBytes int64          `json:"total_bytes"`
	Artifact   state.Artifact `json:"artifact"`
}

type scannedFile struct {
	relPath string
	data    []byte
	sha256  string
	size    int64
}

type secretRule struct {
	name string
	re   *regexp.Regexp
}

var diffSecretRules = []secretRule{
	{name: "openai_api_key", re: regexp.MustCompile(`\bsk-(?:proj-|svcacct-|live-|test-|ant-)?[A-Za-z0-9_-]{16,}\b`)},
	{name: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`)},
	{name: "github_pat", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)},
	{name: "github_token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`)},
	{name: "aws_access_key_id", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{name: "aws_secret_access_key", re: regexp.MustCompile(`(?i)\bAWS_SECRET_ACCESS_KEY\s*[:=]\s*["']?[^\s"']{12,}["']?`)},
	{name: "linear_api_key", re: regexp.MustCompile(`\blin_api_[A-Za-z0-9]{12,}\b`)},
	{name: "slack_token", re: regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)},
	{name: "pem_private_key", re: regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`)},
	{name: "bearer_or_basic_auth", re: regexp.MustCompile(`(?i)\b(?:bearer|basic)[ \t]+[A-Za-z0-9._~+/=-]{16,}`)},
	{name: "jwt_token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)},
	{name: "url_credentials", re: regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`)},
	{name: "env_secret_assignment", re: regexp.MustCompile(`\b(?:export[ \t]+)?[A-Z][A-Z0-9_]*(?:API_KEY|SECRET_KEY|ACCESS_KEY|PRIVATE_KEY|SECRET|TOKEN|PASSWORD|PASSWD|CREDENTIAL)[A-Z0-9_]*[ \t]*=[ \t]*["']?[^\s"'#]{8,}["']?`)},
}

// PackageWorkspaceDiff scans and validates baseDir and headDir against sandbox.ValidateTransferEntry
// rules, builds a deterministic sorted unified diff, computes a deterministic DiffSHA, scans for
// accidental secret leakage before publication, and packages redacted state.Artifact metadata.
func PackageWorkspaceDiff(baseDir, headDir string, limits sandbox.TransferLimits) (DiffPackage, error) {
	limits = normalizeLimits(limits)

	baseFiles, err := scanValidatedTree(baseDir, limits)
	if err != nil {
		return DiffPackage{}, fmt.Errorf("scan base workspace: %w", err)
	}
	headFiles, err := scanValidatedTree(headDir, limits)
	if err != nil {
		return DiffPackage{}, fmt.Errorf("scan head workspace: %w", err)
	}

	pathSet := make(map[string]struct{}, len(baseFiles)+len(headFiles))
	for p := range baseFiles {
		pathSet[p] = struct{}{}
	}
	for p := range headFiles {
		pathSet[p] = struct{}{}
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	var (
		changes    []FileChange
		added      []string
		modified   []string
		deleted    []string
		patchBuf   strings.Builder
		canonBuf   strings.Builder
		totalBytes int64
	)

	for _, relPath := range allPaths {
		baseF, inBase := baseFiles[relPath]
		headF, inHead := headFiles[relPath]

		switch {
		case !inBase && inHead:
			binary := isBinary(headF.data)
			udiff := buildUnifiedDiff(relPath, ChangeAdded, nil, headF.data, binary)
			fc := FileChange{
				Path:        relPath,
				Kind:        ChangeAdded,
				HeadSHA256:  headF.sha256,
				HeadSize:    headF.size,
				Binary:      binary,
				UnifiedDiff: udiff,
			}
			if err := scanFileChangeForSecrets(relPath, udiff, headF.data); err != nil {
				return DiffPackage{}, err
			}
			changes = append(changes, fc)
			added = append(added, relPath)
			totalBytes += headF.size
			appendCanonicalChange(&canonBuf, &patchBuf, fc)

		case inBase && !inHead:
			binary := isBinary(baseF.data)
			udiff := buildUnifiedDiff(relPath, ChangeDeleted, baseF.data, nil, binary)
			fc := FileChange{
				Path:        relPath,
				Kind:        ChangeDeleted,
				BaseSHA256:  baseF.sha256,
				BaseSize:    baseF.size,
				Binary:      binary,
				UnifiedDiff: udiff,
			}
			if err := scanTextWithLocation(relPath, udiff); err != nil {
				return DiffPackage{}, err
			}
			changes = append(changes, fc)
			deleted = append(deleted, relPath)
			totalBytes += baseF.size
			appendCanonicalChange(&canonBuf, &patchBuf, fc)

		case inBase && inHead:
			if baseF.sha256 == headF.sha256 && bytes.Equal(baseF.data, headF.data) {
				continue
			}
			binary := isBinary(baseF.data) || isBinary(headF.data)
			udiff := buildUnifiedDiff(relPath, ChangeModified, baseF.data, headF.data, binary)
			fc := FileChange{
				Path:        relPath,
				Kind:        ChangeModified,
				BaseSHA256:  baseF.sha256,
				HeadSHA256:  headF.sha256,
				BaseSize:    baseF.size,
				HeadSize:    headF.size,
				Binary:      binary,
				UnifiedDiff: udiff,
			}
			if err := scanFileChangeForSecrets(relPath, udiff, headF.data); err != nil {
				return DiffPackage{}, err
			}
			changes = append(changes, fc)
			modified = append(modified, relPath)
			totalBytes += headF.size
			appendCanonicalChange(&canonBuf, &patchBuf, fc)
		}
	}

	patch := patchBuf.String()
	if err := ScanDiffForSecrets(patch); err != nil {
		return DiffPackage{}, err
	}

	diffSHA := state.ComputeSHA256([]byte(canonBuf.String()))
	shortSHA := diffSHA[:12]

	artifact := state.Artifact{
		ID:        state.ArtifactID("diff-" + shortSHA),
		Kind:      "workspace_diff",
		Path:      "artifacts/diff-" + shortSHA + ".patch",
		SHA256:    diffSHA,
		SizeBytes: int64(len(patch)),
		Redacted:  true,
		CreatedAt: time.Now().UTC(),
	}

	return DiffPackage{
		Changes:    changes,
		Added:      added,
		Modified:   modified,
		Deleted:    deleted,
		Patch:      patch,
		DiffSHA:    diffSHA,
		TotalBytes: totalBytes,
		Artifact:   artifact,
	}, nil
}

// ScanDiffForSecrets scans arbitrary diff or PR text for accidental secret leakage.
// It fails closed with ErrSecretInDiff and never reflects secret material in the error.
func ScanDiffForSecrets(text string) error {
	return scanTextWithLocation("diff", text)
}

func scanFileChangeForSecrets(relPath, udiff string, headData []byte) error {
	if err := scanTextWithLocation(relPath, udiff); err != nil {
		return err
	}
	if len(headData) > 0 {
		if err := scanTextWithLocation(relPath, string(headData)); err != nil {
			return err
		}
	}
	return nil
}

func scanTextWithLocation(location, text string) error {
	if text == "" {
		return nil
	}

	var matchedRules []string
	seen := make(map[string]bool)
	for _, rule := range diffSecretRules {
		if rule.re.MatchString(text) && !seen[rule.name] {
			seen[rule.name] = true
			matchedRules = append(matchedRules, rule.name)
		}
	}

	// Cross-check against model egress secret guard as defense in depth.
	if findings, err := model.ScanRequestForSecrets(model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: text}},
	}); err != nil {
		for _, f := range findings {
			if !seen[f.Rule] {
				seen[f.Rule] = true
				matchedRules = append(matchedRules, f.Rule)
			}
		}
		if len(matchedRules) == 0 {
			matchedRules = append(matchedRules, "model_egress_guard")
		}
	}

	if len(matchedRules) > 0 {
		sort.Strings(matchedRules)
		return fmt.Errorf("%w: blocked %d rule(s) at %s [%s]",
			ErrSecretInDiff, len(matchedRules), location, strings.Join(matchedRules, ", "))
	}
	return nil
}

func normalizeLimits(l sandbox.TransferLimits) sandbox.TransferLimits {
	defaults := sandbox.DefaultTransferLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = defaults.MaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = defaults.MaxTotalBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = defaults.MaxFiles
	}
	return l
}

func scanValidatedTree(root string, limits sandbox.TransferLimits) (map[string]scannedFile, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat workspace %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: workspace %q is not a directory", sandbox.ErrTransferRejected, root)
	}

	canonRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace %q: %w", root, err)
	}

	files := make(map[string]scannedFile)
	var fileCount int
	var totalBytes int64

	walkErr := filepath.WalkDir(canonRoot, func(currentPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if currentPath == canonRoot {
			return nil
		}

		relOS, err := filepath.Rel(canonRoot, currentPath)
		if err != nil {
			return fmt.Errorf("%w: compute relative path: %v", sandbox.ErrTransferRejected, err)
		}
		relSlash := filepath.ToSlash(relOS)

		mode := d.Type()
		if mode&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(currentPath)
			if readErr != nil {
				return fmt.Errorf("%w: read symlink %q: %v", sandbox.ErrTransferRejected, relSlash, readErr)
			}
			entry := sandbox.TransferEntry{
				RelPath:    relSlash,
				IsSymlink:  true,
				LinkTarget: filepath.ToSlash(target),
			}
			if valErr := sandbox.ValidateTransferEntry(entry, limits); valErr != nil {
				return valErr
			}
			// Even if AllowSymlinks is ever enabled, refuse symlinks resolving outside canonRoot.
			resolved, evalErr := filepath.EvalSymlinks(currentPath)
			if evalErr != nil || !isSubpath(canonRoot, resolved) {
				return fmt.Errorf("%w: symlink %q escapes workspace root", sandbox.ErrTransferRejected, relSlash)
			}
			return nil
		}

		if d.IsDir() {
			return sandbox.ValidateTransferEntry(sandbox.TransferEntry{
				RelPath: relSlash,
				Size:    0,
			}, limits)
		}

		if !mode.IsRegular() {
			return fmt.Errorf("%w: non-regular file %q is not permitted", sandbox.ErrTransferRejected, relSlash)
		}

		statInfo, statErr := os.Lstat(currentPath)
		if statErr != nil {
			return statErr
		}
		if err := sandbox.ValidateTransferEntry(sandbox.TransferEntry{
			RelPath: relSlash,
			Size:    statInfo.Size(),
		}, limits); err != nil {
			return err
		}

		if fileCount+1 > limits.MaxFiles {
			return fmt.Errorf("%w: file count exceeds limit (%d)", sandbox.ErrTransferRejected, limits.MaxFiles)
		}
		if totalBytes+statInfo.Size() > limits.MaxTotalBytes {
			return fmt.Errorf("%w: total workspace bytes exceed limit (%d)", sandbox.ErrTransferRejected, limits.MaxTotalBytes)
		}

		remaining := limits.MaxTotalBytes - totalBytes
		maxRead := min(limits.MaxFileBytes, remaining)
		data, readErr := readRegularFileBounded(currentPath, maxRead)
		if readErr != nil {
			return readErr
		}

		fileCount++
		totalBytes += int64(len(data))
		files[relSlash] = scannedFile{
			relPath: relSlash,
			data:    data,
			sha256:  state.ComputeSHA256(data),
			size:    int64(len(data)),
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return files, nil
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: file grew beyond limit while reading (%d > %d)",
			sandbox.ErrTransferRejected, len(data), maxBytes)
	}
	return data, nil
}

func isSubpath(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0
}

func appendCanonicalChange(canonBuf, patchBuf *strings.Builder, fc FileChange) {
	fmt.Fprintf(canonBuf, "CHANGE %s %s base=%s head=%s binary=%t\n",
		fc.Kind, fc.Path, fc.BaseSHA256, fc.HeadSHA256, fc.Binary)
	canonBuf.WriteString(fc.UnifiedDiff)
	if !strings.HasSuffix(fc.UnifiedDiff, "\n") {
		canonBuf.WriteByte('\n')
	}
	patchBuf.WriteString(fc.UnifiedDiff)
	if !strings.HasSuffix(fc.UnifiedDiff, "\n") {
		patchBuf.WriteByte('\n')
	}
}

func buildUnifiedDiff(relPath string, kind FileChangeKind, baseData, headData []byte, binary bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", relPath, relPath)
	if binary {
		switch kind {
		case ChangeAdded:
			fmt.Fprintf(&b, "Binary files /dev/null and b/%s differ\n", relPath)
		case ChangeDeleted:
			fmt.Fprintf(&b, "Binary files a/%s and /dev/null differ\n", relPath)
		default:
			fmt.Fprintf(&b, "Binary files a/%s and b/%s differ\n", relPath, relPath)
		}
		return b.String()
	}

	switch kind {
	case ChangeAdded:
		lines := splitLines(headData)
		fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", relPath)
		if len(lines) > 0 {
			fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
			for _, line := range lines {
				b.WriteByte('+')
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
		return b.String()

	case ChangeDeleted:
		lines := splitLines(baseData)
		fmt.Fprintf(&b, "--- a/%s\n+++ /dev/null\n", relPath)
		if len(lines) > 0 {
			fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(lines))
			for _, line := range lines {
				b.WriteByte('-')
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
		return b.String()

	default:
		oldLines := splitLines(baseData)
		newLines := splitLines(headData)
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", relPath, relPath)
		writeModifiedHunk(&b, oldLines, newLines)
		return b.String()
	}
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := string(data)
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func writeModifiedHunk(b *strings.Builder, oldLines, newLines []string) {
	// Trim common prefix and suffix to emit a tight, deterministic unified hunk.
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	const ctxLines = 3
	hunkOldStart := max(0, prefix-ctxLines)
	hunkNewStart := max(0, prefix-ctxLines)
	hunkOldEnd := min(len(oldLines), oldEnd+ctxLines)
	hunkNewEnd := min(len(newLines), newEnd+ctxLines)

	oldCount := hunkOldEnd - hunkOldStart
	newCount := hunkNewEnd - hunkNewStart
	fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", hunkOldStart+1, oldCount, hunkNewStart+1, newCount)

	for i := hunkOldStart; i < prefix; i++ {
		b.WriteByte(' ')
		b.WriteString(oldLines[i])
		b.WriteByte('\n')
	}
	for i := prefix; i < oldEnd; i++ {
		b.WriteByte('-')
		b.WriteString(oldLines[i])
		b.WriteByte('\n')
	}
	for i := prefix; i < newEnd; i++ {
		b.WriteByte('+')
		b.WriteString(newLines[i])
		b.WriteByte('\n')
	}
	for i := oldEnd; i < hunkOldEnd; i++ {
		b.WriteByte(' ')
		b.WriteString(oldLines[i])
		b.WriteByte('\n')
	}
}
