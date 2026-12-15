package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
)

// Controlled local tool names exposed to the model.
const (
	ToolListFiles  = "list_files"
	ToolReadFile   = "read_file"
	ToolWriteFile  = "write_file"
	ToolRunCommand = "run_command"
)

// Safe default operational limits for local tool execution.
const (
	DefaultMaxReadBytes   int64 = 512 * 1024 // 512 KiB
	DefaultMaxWriteBytes  int64 = 512 * 1024 // 512 KiB
	DefaultMaxListEntries int   = 500
)

// CommandRule defines allowlist constraints for a single executable under run_command.
type CommandRule struct {
	// AllowedSubcommands, when non-empty, requires args[0] to match one of these subcommands.
	AllowedSubcommands []string
	// BlockedFlags rejects matching flags (exact or flag=value prefix) anywhere in args.
	BlockedFlags []string
}

// DefaultAllowedCommands returns Fragua's conservative default command allowlist
// for run_command: go, node, npm, and strictly read-only git subcommands.
func DefaultAllowedCommands() map[string]CommandRule {
	return map[string]CommandRule{
		"go":   {},
		"node": {},
		"npm":  {},
		"git": {
			AllowedSubcommands: []string{
				"status",
				"diff",
				"log",
				"show",
				"rev-parse",
				"ls-files",
				"grep",
			},
			BlockedFlags: []string{
				"-c",
				"-C",
				"--config-env",
				"--exec-path",
				"--git-dir",
				"--work-tree",
				"--upload-pack",
				"--receive-pack",
				"--ext-diff",
				"--textconv",
				"--output",
			},
		},
	}
}

// ToolConfig configures the controlled local ToolExecutor.
type ToolConfig struct {
	WorkspaceRoot      string
	Sandbox            sandbox.Runner
	GuestWorkdir       string
	MaxReadBytes       int64
	MaxWriteBytes      int64
	MaxToolOutputBytes int
	MaxListEntries     int
	CommandTimeout     time.Duration
	RedactSecrets      bool
	AllowedCommands    map[string]CommandRule
}

// ToolResult is the structured JSON payload returned to the model via model.RoleTool.
type ToolResult struct {
	Tool      string   `json:"tool"`
	OK        bool     `json:"ok"`
	Path      string   `json:"path,omitempty"`
	Files     []string `json:"files,omitempty"`
	Content   string   `json:"content,omitempty"`
	Bytes     int      `json:"bytes,omitempty"`
	Command   []string `json:"command,omitempty"`
	Stdout    string   `json:"stdout,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
	ExitCode  int      `json:"exit_code,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
	Redacted  bool     `json:"redacted,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// JSON marshals the structured ToolResult into deterministic JSON.
func (r ToolResult) JSON() string {
	data, err := json.Marshal(r)
	if err != nil {
		return `{"ok":false,"error":"failed to marshal tool result"}`
	}
	return string(data)
}

// ToolExecutor validates and dispatches allowlisted local tool calls within strict
// workspace, secret, size, and sandbox boundaries.
type ToolExecutor struct {
	rootCanon          string
	sandbox            sandbox.Runner
	guestWorkdir       string
	maxReadBytes       int64
	maxWriteBytes      int64
	maxToolOutputBytes int
	maxListEntries     int
	commandTimeout     time.Duration
	redactSecrets      bool
	allowedCommands    map[string]CommandRule
	definitions        []model.ToolDefinition
}

// NewToolExecutor constructs a fail-closed ToolExecutor rooted at cfg.WorkspaceRoot.
func NewToolExecutor(cfg ToolConfig) (*ToolExecutor, error) {
	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return nil, fmt.Errorf("%w: workspace root must not be empty", ErrToolDisallowed)
	}
	info, err := os.Stat(cfg.WorkspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("worker: stat workspace root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: workspace root %q is not a directory", ErrToolDisallowed, cfg.WorkspaceRoot)
	}
	rootCanon, err := filepath.EvalSymlinks(cfg.WorkspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("worker: resolve workspace root: %w", err)
	}

	guestWorkdir := cfg.GuestWorkdir
	if strings.TrimSpace(guestWorkdir) == "" {
		guestWorkdir = sandbox.DefaultGuestWork
	}
	guestWorkdir, err = validateGuestWorkdirPath(guestWorkdir)
	if err != nil {
		return nil, err
	}

	maxRead := cfg.MaxReadBytes
	if maxRead <= 0 {
		maxRead = DefaultMaxReadBytes
	}
	maxWrite := cfg.MaxWriteBytes
	if maxWrite <= 0 {
		maxWrite = DefaultMaxWriteBytes
	}
	maxOut := cfg.MaxToolOutputBytes
	if maxOut <= 0 {
		maxOut = DefaultMaxToolOutputBytes
	}
	maxList := cfg.MaxListEntries
	if maxList <= 0 {
		maxList = DefaultMaxListEntries
	}
	cmdTimeout := cfg.CommandTimeout
	if cmdTimeout <= 0 || cmdTimeout > sandbox.MaxExecTimeout {
		cmdTimeout = sandbox.DefaultExecTimeout
	}

	allowed := cfg.AllowedCommands
	if allowed == nil {
		allowed = DefaultAllowedCommands()
	}
	allowedCopy := make(map[string]CommandRule, len(allowed))
	for name, rule := range allowed {
		if err := validateCommandNameToken(name); err != nil {
			return nil, fmt.Errorf("%w: invalid allowed command %q: %v", ErrToolDisallowed, name, err)
		}
		allowedCopy[name] = CommandRule{
			AllowedSubcommands: slices.Clone(rule.AllowedSubcommands),
			BlockedFlags:       slices.Clone(rule.BlockedFlags),
		}
	}

	return &ToolExecutor{
		rootCanon:          rootCanon,
		sandbox:            cfg.Sandbox,
		guestWorkdir:       guestWorkdir,
		maxReadBytes:       maxRead,
		maxWriteBytes:      maxWrite,
		maxToolOutputBytes: maxOut,
		maxListEntries:     maxList,
		commandTimeout:     cmdTimeout,
		redactSecrets:      cfg.RedactSecrets,
		allowedCommands:    allowedCopy,
		definitions:        buildToolDefinitions(),
	}, nil
}

// Definitions returns a defensive copy of the allowlisted model.ToolDefinition schemas.
func (e *ToolExecutor) Definitions() []model.ToolDefinition {
	out := make([]model.ToolDefinition, len(e.definitions))
	for i, d := range e.definitions {
		cp := d
		if len(d.Parameters) > 0 {
			cp.Parameters = make(map[string]model.ToolParamSchema, len(d.Parameters))
			for k, v := range d.Parameters {
				p := v
				if v.Items != nil {
					itemCopy := *v.Items
					p.Items = &itemCopy
				}
				if len(v.Enum) > 0 {
					p.Enum = slices.Clone(v.Enum)
				}
				cp.Parameters[k] = p
			}
		}
		out[i] = cp
	}
	return out
}

// IsSideEffecting reports whether toolName mutates workspace state or executes commands.
func (e *ToolExecutor) IsSideEffecting(toolName string) bool {
	return toolName == ToolWriteFile || toolName == ToolRunCommand
}

// ValidateCall strictly validates call against model.ValidateToolCalls and all
// tool-specific workspace, secret, size, and command allowlist rules without executing side effects.
func (e *ToolExecutor) ValidateCall(call model.ToolCall) error {
	if err := model.ValidateToolCalls([]model.ToolCall{call}, e.definitions); err != nil {
		return fmt.Errorf("%w: %w", ErrToolDisallowed, err)
	}

	switch call.Name {
	case ToolListFiles:
		var args listFilesArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return fmt.Errorf("%w: decode list_files args: %v", ErrToolDisallowed, err)
		}
		_, _, err := e.resolveListDir(args.Path)
		return err

	case ToolReadFile:
		var args readFileArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return fmt.Errorf("%w: decode read_file args: %v", ErrToolDisallowed, err)
		}
		if args.MaxBytes < 0 {
			return fmt.Errorf("%w: max_bytes must be >= 0", ErrToolDisallowed)
		}
		_, _, err := e.validateFilePath(args.Path, 0, e.maxReadBytes)
		return err

	case ToolWriteFile:
		var args writeFileArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return fmt.Errorf("%w: decode write_file args: %v", ErrToolDisallowed, err)
		}
		if !utf8.ValidString(args.Content) {
			return fmt.Errorf("%w: write_file content must be valid UTF-8", ErrToolDisallowed)
		}
		_, _, err := e.validateFilePath(args.Path, int64(len(args.Content)), e.maxWriteBytes)
		return err

	case ToolRunCommand:
		var args runCommandArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return fmt.Errorf("%w: decode run_command args: %v", ErrToolDisallowed, err)
		}
		_, _, _, err := e.validateCommand(args)
		return err

	default:
		return fmt.Errorf("%w: unknown tool %q", ErrToolDisallowed, call.Name)
	}
}

// Execute re-validates call against the allowlist & schema and runs the permitted tool.
func (e *ToolExecutor) Execute(ctx context.Context, taskID string, call model.ToolCall) (ToolResult, error) {
	if err := e.ValidateCall(call); err != nil {
		return ToolResult{}, err
	}

	switch call.Name {
	case ToolListFiles:
		return e.execListFiles(ctx, call.Arguments)
	case ToolReadFile:
		return e.execReadFile(ctx, call.Arguments)
	case ToolWriteFile:
		return e.execWriteFile(ctx, call.Arguments)
	case ToolRunCommand:
		return e.execRunCommand(ctx, taskID, call.Arguments)
	default:
		return ToolResult{}, fmt.Errorf("%w: unknown tool %q", ErrToolDisallowed, call.Name)
	}
}

type listFilesArgs struct {
	Path       string `json:"path,omitempty"`
	MaxEntries int    `json:"max_entries,omitempty"`
}

type readFileArgs struct {
	Path     string `json:"path"`
	MaxBytes int    `json:"max_bytes,omitempty"`
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type runCommandArgs struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Workdir string   `json:"workdir,omitempty"`
}

func (e *ToolExecutor) execListFiles(ctx context.Context, raw json.RawMessage) (ToolResult, error) {
	var args listFilesArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, fmt.Errorf("%w: decode list_files args: %v", ErrToolDisallowed, err)
	}

	cleanRel, fullDir, err := e.resolveListDir(args.Path)
	if err != nil {
		return ToolResult{}, err
	}

	limit := e.maxListEntries
	if args.MaxEntries > 0 && args.MaxEntries < limit {
		limit = args.MaxEntries
	}

	info, err := os.Lstat(fullDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ToolResult{Tool: ToolListFiles, OK: false, Path: cleanRel, Error: "directory not found"}, nil
		}
		return ToolResult{}, fmt.Errorf("worker: stat list_files target: %w", err)
	}
	if !info.IsDir() {
		return ToolResult{Tool: ToolListFiles, OK: false, Path: cleanRel, Error: "path is not a directory"}, nil
	}

	transferLimits := sandbox.TransferLimits{
		MaxFileBytes:  sandbox.DefaultMaxFileBytes,
		MaxTotalBytes: sandbox.DefaultMaxTotalBytes,
		MaxFiles:      sandbox.DefaultMaxFiles,
		AllowSymlinks: false,
	}

	var files []string
	truncated := false
	stopWalk := errors.New("limit reached")

	walkErr := filepath.WalkDir(fullDir, func(current string, d fs.DirEntry, walkInErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkInErr != nil {
			return nil
		}
		if current == fullDir {
			return nil
		}

		relOS, err := filepath.Rel(e.rootCanon, current)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relOS)

		mode := d.Type()
		if mode&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			// Skip forbidden sensitive directories (.ssh, .aws, .gnupg, .kube) without failing the listing.
			if err := sandbox.ValidateTransferEntry(sandbox.TransferEntry{RelPath: relSlash}, transferLimits); err != nil {
				return filepath.SkipDir
			}
			return nil
		}

		if !mode.IsRegular() {
			return nil
		}

		entry := sandbox.TransferEntry{
			RelPath: relSlash,
			Size:    0,
		}
		if err := sandbox.ValidateTransferEntry(entry, transferLimits); err != nil {
			// Omit forbidden secret files cleanly.
			return nil
		}

		if len(files) >= limit {
			truncated = true
			return stopWalk
		}
		files = append(files, relSlash)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, stopWalk) {
		return ToolResult{}, walkErr
	}

	sort.Strings(files)
	if files == nil {
		files = []string{}
	}

	return ToolResult{
		Tool:      ToolListFiles,
		OK:        true,
		Path:      cleanRel,
		Files:     files,
		Truncated: truncated,
	}, nil
}

func (e *ToolExecutor) execReadFile(ctx context.Context, raw json.RawMessage) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}

	var args readFileArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, fmt.Errorf("%w: decode read_file args: %v", ErrToolDisallowed, err)
	}

	cleanRel, fullPath, err := e.validateFilePath(args.Path, 0, e.maxReadBytes)
	if err != nil {
		return ToolResult{}, err
	}

	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ToolResult{Tool: ToolReadFile, OK: false, Path: cleanRel, Error: "file not found"}, nil
		}
		return ToolResult{}, fmt.Errorf("worker: lstat %q: %w", cleanRel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ToolResult{}, fmt.Errorf("%w: symlink read rejected (%q)", ErrToolDisallowed, cleanRel)
	}
	if !info.Mode().IsRegular() {
		return ToolResult{}, fmt.Errorf("%w: non-regular file read rejected (%q)", ErrToolDisallowed, cleanRel)
	}
	if info.Size() > e.maxReadBytes {
		return ToolResult{}, fmt.Errorf("%w: file %q exceeds max read size (%d > %d)", ErrToolDisallowed, cleanRel, info.Size(), e.maxReadBytes)
	}

	// Re-verify resolved canonical path stays inside workspace root.
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return ToolResult{}, fmt.Errorf("worker: resolve path %q: %w", cleanRel, err)
	}
	if !pathWithinRoot(e.rootCanon, resolved) {
		return ToolResult{}, fmt.Errorf("%w: path %q escapes workspace root", ErrToolDisallowed, cleanRel)
	}

	f, err := os.Open(resolved)
	if err != nil {
		return ToolResult{}, fmt.Errorf("worker: open %q: %w", cleanRel, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, e.maxReadBytes+1))
	if err != nil {
		return ToolResult{}, fmt.Errorf("worker: read %q: %w", cleanRel, err)
	}
	if int64(len(data)) > e.maxReadBytes {
		return ToolResult{}, fmt.Errorf("%w: file %q grew beyond max read size (%d)", ErrToolDisallowed, cleanRel, e.maxReadBytes)
	}
	if !utf8.Valid(data) {
		return ToolResult{}, fmt.Errorf("%w: file %q is not valid UTF-8", ErrToolDisallowed, cleanRel)
	}

	content := string(data)
	redacted := false
	if e.redactSecrets {
		content, redacted = redactSecretText(content)
	}

	outLimit := e.maxToolOutputBytes
	if args.MaxBytes > 0 && args.MaxBytes < outLimit {
		outLimit = args.MaxBytes
	}
	content, truncated := truncateUTF8Bytes(content, outLimit)

	return ToolResult{
		Tool:      ToolReadFile,
		OK:        true,
		Path:      cleanRel,
		Content:   content,
		Bytes:     len(content),
		Truncated: truncated,
		Redacted:  redacted,
	}, nil
}

func (e *ToolExecutor) execWriteFile(ctx context.Context, raw json.RawMessage) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}

	var args writeFileArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, fmt.Errorf("%w: decode write_file args: %v", ErrToolDisallowed, err)
	}
	if !utf8.ValidString(args.Content) {
		return ToolResult{}, fmt.Errorf("%w: write_file content must be valid UTF-8", ErrToolDisallowed)
	}

	data := []byte(args.Content)
	cleanRel, fullPath, err := e.validateFilePath(args.Path, int64(len(data)), e.maxWriteBytes)
	if err != nil {
		return ToolResult{}, err
	}

	parentDir := filepath.Dir(fullPath)
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return ToolResult{}, fmt.Errorf("worker: create parent dirs for %q: %w", cleanRel, err)
	}

	resolvedParent, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		return ToolResult{}, fmt.Errorf("worker: resolve parent dir for %q: %w", cleanRel, err)
	}
	if !pathWithinRoot(e.rootCanon, resolvedParent) {
		return ToolResult{}, fmt.Errorf("%w: parent directory for %q escapes workspace root", ErrToolDisallowed, cleanRel)
	}

	targetPath := filepath.Join(resolvedParent, filepath.Base(fullPath))
	if info, err := os.Lstat(targetPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ToolResult{}, fmt.Errorf("%w: cannot overwrite symlink %q", ErrToolDisallowed, cleanRel)
		}
		if info.IsDir() {
			return ToolResult{}, fmt.Errorf("%w: target %q is a directory", ErrToolDisallowed, cleanRel)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ToolResult{}, fmt.Errorf("worker: stat target %q: %w", cleanRel, err)
	}

	if err := atomicWriteWorkspaceFile(targetPath, data, 0o644); err != nil {
		return ToolResult{}, fmt.Errorf("worker: write %q: %w", cleanRel, err)
	}

	return ToolResult{
		Tool:  ToolWriteFile,
		OK:    true,
		Path:  cleanRel,
		Bytes: len(data),
	}, nil
}

func (e *ToolExecutor) execRunCommand(ctx context.Context, taskID string, raw json.RawMessage) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if e.sandbox == nil {
		return ToolResult{}, fmt.Errorf("%w: sandbox runner is not configured", ErrToolDisallowed)
	}

	var args runCommandArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, fmt.Errorf("%w: decode run_command args: %v", ErrToolDisallowed, err)
	}

	cmdName, cmdArgs, workdir, err := e.validateCommand(args)
	if err != nil {
		return ToolResult{}, err
	}

	argv := append([]string{cmdName}, cmdArgs...)
	timeout := e.commandTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ToolResult{}, context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}

	execRes, execErr := e.sandbox.Exec(ctx, sandbox.ExecRequest{
		TaskID:  taskID,
		Workdir: workdir,
		Command: argv,
		Timeout: timeout,
	})

	if execErr != nil {
		// Propagate cancellation/timeout or infrastructure errors without an exit code.
		if ctx.Err() != nil || errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded) {
			return ToolResult{}, execErr
		}
		if execRes.ExitCode <= 0 {
			return ToolResult{}, execErr
		}
	}

	stdout := execRes.Stdout
	stderr := execRes.Stderr
	redacted := false
	if e.redactSecrets {
		var r1, r2 bool
		stdout, r1 = redactSecretText(stdout)
		stderr, r2 = redactSecretText(stderr)
		redacted = r1 || r2
	}

	truncated := false
	if len(stdout)+len(stderr) > e.maxToolOutputBytes {
		half := e.maxToolOutputBytes / 2
		if half < 1 {
			half = 1
		}
		var t1, t2 bool
		if len(stdout) > e.maxToolOutputBytes-min(len(stderr), half) {
			stdoutLimit := e.maxToolOutputBytes - min(len(stderr), half)
			stdout, t1 = truncateUTF8Bytes(stdout, stdoutLimit)
		}
		remaining := e.maxToolOutputBytes - len(stdout)
		if remaining < 0 {
			remaining = 0
		}
		stderr, t2 = truncateUTF8Bytes(stderr, remaining)
		truncated = t1 || t2
	}

	res := ToolResult{
		Tool:      ToolRunCommand,
		OK:        execErr == nil && execRes.ExitCode == 0,
		Command:   argv,
		Stdout:    stdout,
		Stderr:    stderr,
		ExitCode:  execRes.ExitCode,
		Truncated: truncated,
		Redacted:  redacted,
	}
	if !res.OK && execErr != nil {
		res.Error = execErr.Error()
	}
	return res, nil
}

func (e *ToolExecutor) resolveListDir(rawPath string) (string, string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		return ".", e.rootCanon, nil
	}
	cleanRel, fullPath, err := e.validateFilePath(trimmed, 0, e.maxReadBytes)
	if err != nil {
		return "", "", err
	}
	return cleanRel, fullPath, nil
}

func (e *ToolExecutor) validateFilePath(rawPath string, sizeBytes int64, maxBytes int64) (string, string, error) {
	limits := sandbox.TransferLimits{
		MaxFileBytes:  maxBytes,
		MaxTotalBytes: sandbox.DefaultMaxTotalBytes,
		MaxFiles:      sandbox.DefaultMaxFiles,
		AllowSymlinks: false,
	}
	entry := sandbox.TransferEntry{
		RelPath: rawPath,
		Size:    sizeBytes,
	}
	if err := sandbox.ValidateTransferEntry(entry, limits); err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrToolDisallowed, err)
	}

	normalized := strings.ReplaceAll(rawPath, `\`, "/")
	cleanRel := path.Clean(normalized)
	fullPath := filepath.Join(e.rootCanon, filepath.FromSlash(cleanRel))
	if !pathWithinRoot(e.rootCanon, fullPath) {
		return "", "", fmt.Errorf("%w: path %q escapes workspace root", ErrToolDisallowed, rawPath)
	}

	// Reject symlinks at any existing path component from workspace root down to the target.
	segments := strings.Split(cleanRel, "/")
	cur := e.rootCanon
	for _, seg := range segments {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", "", fmt.Errorf("worker: lstat path segment %q: %w", seg, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("%w: symlink component %q in %q is forbidden", ErrToolDisallowed, seg, rawPath)
		}
	}

	return cleanRel, fullPath, nil
}

func (e *ToolExecutor) validateCommand(args runCommandArgs) (string, []string, string, error) {
	cmdName := strings.TrimSpace(args.Command)
	if err := validateCommandNameToken(cmdName); err != nil {
		return "", nil, "", fmt.Errorf("%w: %v", ErrToolDisallowed, err)
	}

	rule, ok := e.allowedCommands[cmdName]
	if !ok {
		return "", nil, "", fmt.Errorf("%w: command %q is not allowlisted", ErrToolDisallowed, cmdName)
	}

	for i, arg := range args.Args {
		if err := validateCommandArg(arg); err != nil {
			return "", nil, "", fmt.Errorf("%w: arg[%d]: %v", ErrToolDisallowed, i, err)
		}
	}

	if len(rule.AllowedSubcommands) > 0 {
		if len(args.Args) == 0 {
			return "", nil, "", fmt.Errorf("%w: command %q requires an allowlisted subcommand", ErrToolDisallowed, cmdName)
		}
		sub := args.Args[0]
		if !slices.Contains(rule.AllowedSubcommands, sub) {
			return "", nil, "", fmt.Errorf("%w: command %q subcommand %q is not allowlisted", ErrToolDisallowed, cmdName, sub)
		}
	}

	if len(rule.BlockedFlags) > 0 {
		for _, arg := range args.Args {
			for _, blocked := range rule.BlockedFlags {
				if arg == blocked || strings.HasPrefix(arg, blocked+"=") {
					return "", nil, "", fmt.Errorf("%w: flag %q is blocked for command %q", ErrToolDisallowed, arg, cmdName)
				}
			}
		}
	}

	workdir := e.guestWorkdir
	if strings.TrimSpace(args.Workdir) != "" {
		var err error
		workdir, err = validateGuestWorkdirPath(args.Workdir)
		if err != nil {
			return "", nil, "", err
		}
	}

	return cmdName, slices.Clone(args.Args), workdir, nil
}

func validateCommandNameToken(name string) error {
	if name == "" {
		return errors.New("command name must not be empty")
	}
	if strings.ContainsAny(name, " \t\r\n/\\;|&`$><\x00") {
		return fmt.Errorf("command name %q contains forbidden characters", name)
	}
	return nil
}

func validateCommandArg(arg string) error {
	if strings.ContainsAny(arg, "\x00\r\n;|&`><") {
		return fmt.Errorf("argument %q contains forbidden shell metacharacter", arg)
	}
	if strings.Contains(arg, "$(") || strings.Contains(arg, "${") {
		return fmt.Errorf("argument %q contains forbidden shell expansion", arg)
	}
	return nil
}

func validateGuestWorkdirPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') || strings.Contains(raw, `\`) {
		return "", fmt.Errorf("%w: invalid guest workdir %q", ErrToolDisallowed, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: guest workdir traversal rejected (%q)", ErrToolDisallowed, raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned != sandbox.DefaultGuestWork && !strings.HasPrefix(cleaned, sandbox.DefaultGuestWork+"/") {
		return "", fmt.Errorf("%w: guest workdir must stay inside %s, got %q", ErrToolDisallowed, sandbox.DefaultGuestWork, raw)
	}
	return cleaned, nil
}

func pathWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func atomicWriteWorkspaceFile(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".fragua-write-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("atomic rename: %w", err)
	}
	cleanup = false
	return nil
}

var toolSecretRedactionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-(?:proj-|svcacct-|live-|test-|ant-)?[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)\bAWS_SECRET_ACCESS_KEY\s*[:=]\s*["']?[^\s"']{12,}["']?`),
	regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----.*?-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
	regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\bBearer[ \t]+[A-Za-z0-9._~+/-]{16,}=*`),
	regexp.MustCompile(`(?im)^[ \t]*(?:export[ \t]+)?[A-Z][A-Z0-9_]*(?:API_KEY|SECRET_KEY|ACCESS_KEY|PRIVATE_KEY|SECRET|TOKEN|PASSWORD|PASSWD|CREDENTIAL)[A-Z0-9_]*[ \t]*=[ \t]*["']?[^\s"'#]{8,}["']?`),
}

func redactSecretText(text string) (string, bool) {
	if text == "" {
		return text, false
	}
	out := text
	redacted := false
	for _, re := range toolSecretRedactionPatterns {
		if re.MatchString(out) {
			out = re.ReplaceAllString(out, "[REDACTED]")
			redacted = true
		}
	}
	return out, redacted
}

func buildToolDefinitions() []model.ToolDefinition {
	return []model.ToolDefinition{
		{
			Name:        ToolListFiles,
			Description: "List regular files inside the task workspace, omitting forbidden secret files and symlinks.",
			Parameters: map[string]model.ToolParamSchema{
				"path": {
					Type:        model.ParamTypeString,
					Description: "Optional relative subdirectory within workspace root.",
				},
				"max_entries": {
					Type:        model.ParamTypeInteger,
					Description: "Optional maximum number of entries to return.",
				},
			},
		},
		{
			Name:        ToolReadFile,
			Description: "Read a UTF-8 file strictly inside the task workspace.",
			Parameters: map[string]model.ToolParamSchema{
				"path": {
					Type:        model.ParamTypeString,
					Description: "Relative file path inside workspace root.",
					Required:    true,
				},
				"max_bytes": {
					Type:        model.ParamTypeInteger,
					Description: "Optional maximum output bytes to return.",
				},
			},
		},
		{
			Name:        ToolWriteFile,
			Description: "Atomically write a UTF-8 file strictly inside the task workspace.",
			Parameters: map[string]model.ToolParamSchema{
				"path": {
					Type:        model.ParamTypeString,
					Description: "Relative file path inside workspace root.",
					Required:    true,
				},
				"content": {
					Type:        model.ParamTypeString,
					Description: "UTF-8 file content to write.",
					Required:    true,
				},
			},
		},
		{
			Name:        ToolRunCommand,
			Description: "Run an allowlisted command inside the ephemeral task sandbox.",
			Parameters: map[string]model.ToolParamSchema{
				"command": {
					Type:        model.ParamTypeString,
					Description: "Allowlisted executable name (e.g., go, node, npm, git).",
					Required:    true,
				},
				"args": {
					Type:        model.ParamTypeArray,
					Description: "Discrete argument list passed directly without a shell.",
					Items: &model.ToolParamSchema{
						Type: model.ParamTypeString,
					},
				},
				"workdir": {
					Type:        model.ParamTypeString,
					Description: "Optional guest working directory under /work.",
				},
			},
		},
	}
}
