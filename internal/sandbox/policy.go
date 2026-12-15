package sandbox

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	// Approved SMA-159 / SH0-05 resource ceilings for the Lima/VZ sandbox VM.
	MaxCPUs      = 4
	MaxMemoryGiB = 6
	MaxDiskGiB   = 40

	bytesPerKiB int64 = 1024
	bytesPerMiB int64 = 1024 * bytesPerKiB
	bytesPerGiB int64 = 1024 * bytesPerMiB
	bytesPerTiB int64 = 1024 * bytesPerGiB
)

var (
	sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	byteSizePattern     = regexp.MustCompile(`(?i)^([0-9]+)\s*(b|k|kb|kib|m|mb|mib|g|gb|gib|t|tb|tib)?$`)
)

// ValidateLimaManifestFile reads a Lima YAML manifest from disk and validates
// that it satisfies all mandatory Fragua SH0-05 / SMA-159 security controls.
func ValidateLimaManifestFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read lima manifest %q: %w", path, err)
	}
	return ValidateLimaManifest(data)
}

type parsedImage struct {
	location string
	arch     string
	digest   string
}

type parsedManifest struct {
	scalars            map[string]string
	presentKeys        map[string]bool
	mountsPresent      bool
	mountsNonEmpty     bool
	images             []parsedImage
	hasDockerReference bool
}

// ValidateLimaManifest statically parses a Lima YAML template and fails closed
// if any mandatory isolation, resource, SSH, containerd, rosetta, or image-pinning
// invariant is missing or violated.
func ValidateLimaManifest(data []byte) error {
	m, err := parseLimaManifest(data)
	if err != nil {
		return err
	}

	var errs []error

	if v := m.scalars["vmType"]; v != "vz" {
		errs = append(errs, fmt.Errorf("vmType must be \"vz\", got %q", v))
	}

	if v := m.scalars["arch"]; v != "aarch64" {
		errs = append(errs, fmt.Errorf("arch must be \"aarch64\", got %q", v))
	}

	cpusRaw, ok := m.scalars["cpus"]
	if !ok || cpusRaw == "" {
		errs = append(errs, errors.New("cpus must be specified and between 1 and 4"))
	} else {
		cpus, convErr := strconv.Atoi(cpusRaw)
		if convErr != nil || cpus < 1 || cpus > MaxCPUs {
			errs = append(errs, fmt.Errorf("cpus must be between 1 and %d, got %q", MaxCPUs, cpusRaw))
		}
	}

	memRaw, ok := m.scalars["memory"]
	if !ok || memRaw == "" {
		errs = append(errs, fmt.Errorf("memory must be specified and <= %dGiB", MaxMemoryGiB))
	} else {
		memBytes, parseErr := parseByteSize(memRaw)
		if parseErr != nil || memBytes <= 0 || memBytes > int64(MaxMemoryGiB)*bytesPerGiB {
			errs = append(errs, fmt.Errorf("memory must be > 0 and <= %dGiB, got %q", MaxMemoryGiB, memRaw))
		}
	}

	diskRaw, ok := m.scalars["disk"]
	if !ok || diskRaw == "" {
		errs = append(errs, fmt.Errorf("disk must be specified and <= %dGiB", MaxDiskGiB))
	} else {
		diskBytes, parseErr := parseByteSize(diskRaw)
		if parseErr != nil || diskBytes <= 0 || diskBytes > int64(MaxDiskGiB)*bytesPerGiB {
			errs = append(errs, fmt.Errorf("disk must be > 0 and <= %dGiB, got %q", MaxDiskGiB, diskRaw))
		}
	}

	if !m.mountsPresent {
		errs = append(errs, errors.New("mounts must be explicitly set to [] (fail closed)"))
	} else if m.mountsNonEmpty {
		errs = append(errs, errors.New("mounts must be empty; host mounts are forbidden"))
	}

	if err := requireBoolFalse(m.scalars, "ssh.forwardAgent", true); err != nil {
		errs = append(errs, err)
	}
	if err := requireBoolFalse(m.scalars, "ssh.loadDotSSHPubKeys", true); err != nil {
		errs = append(errs, err)
	}
	if err := requireBoolFalse(m.scalars, "ssh.forwardX11", false); err != nil {
		errs = append(errs, err)
	}
	if err := requireBoolFalse(m.scalars, "ssh.forwardX11Trusted", false); err != nil {
		errs = append(errs, err)
	}

	if err := requireBoolFalse(m.scalars, "containerd.system", true); err != nil {
		errs = append(errs, err)
	}
	if err := requireBoolFalse(m.scalars, "containerd.user", true); err != nil {
		errs = append(errs, err)
	}

	if m.presentKeys["docker"] || m.hasDockerReference {
		errs = append(errs, errors.New("docker integration or docker socket references are forbidden"))
	}

	if m.presentKeys["rosetta"] {
		errs = append(errs, errors.New("deprecated top-level rosetta block is forbidden"))
	}
	if err := requireBoolFalse(m.scalars, "vmOpts.vz.rosetta.enabled", false); err != nil {
		errs = append(errs, err)
	}

	if err := requireBoolFalse(m.scalars, "propagateProxyEnv", false); err != nil {
		errs = append(errs, err)
	}
	if err := requireBoolFalse(m.scalars, "nestedVirtualization", false); err != nil {
		errs = append(errs, err)
	}

	if len(m.images) == 0 {
		errs = append(errs, errors.New("images must declare at least one pinned ARM64 cloud image"))
	}
	for i, img := range m.images {
		if !strings.HasPrefix(img.location, "https://") {
			errs = append(errs, fmt.Errorf("image[%d] location must use https://, got %q", i, img.location))
		}
		if img.arch != "aarch64" {
			errs = append(errs, fmt.Errorf("image[%d] arch must be \"aarch64\", got %q", i, img.arch))
		}
		if !sha256DigestPattern.MatchString(img.digest) {
			errs = append(errs, fmt.Errorf("image[%d] digest must be a valid sha256:<64-hex> digest, got %q", i, img.digest))
		}
	}

	return errors.Join(errs...)
}

func requireBoolFalse(scalars map[string]string, key string, required bool) error {
	val, ok := scalars[key]
	if !ok {
		if required {
			return fmt.Errorf("%s must be explicitly set to false", key)
		}
		return nil
	}
	if strings.ToLower(val) != "false" {
		return fmt.Errorf("%s must be false, got %q", key, val)
	}
	return nil
}

func parseByteSize(raw string) (int64, error) {
	match := byteSizePattern.FindStringSubmatch(strings.TrimSpace(raw))
	if match == nil {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	n, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size number %q: %w", raw, err)
	}
	unit := strings.ToLower(match[2])
	switch unit {
	case "", "b":
		return n, nil
	case "k", "kb", "kib":
		return n * bytesPerKiB, nil
	case "m", "mb", "mib":
		return n * bytesPerMiB, nil
	case "g", "gb", "gib":
		return n * bytesPerGiB, nil
	case "t", "tb", "tib":
		return n * bytesPerTiB, nil
	default:
		return 0, fmt.Errorf("unsupported byte unit %q", unit)
	}
}

type indentFrame struct {
	indent int
	key    string
}

func parseLimaManifest(data []byte) (*parsedManifest, error) {
	m := &parsedManifest{
		scalars:     make(map[string]string),
		presentKeys: make(map[string]bool),
	}

	var (
		stack            []indentFrame
		inBlockScalar    bool
		blockScalarOwner int
		activeListKey    string
		activeListIndent int
		currentImage     *parsedImage
	)

	flushImage := func() {
		if currentImage != nil {
			m.images = append(m.images, *currentImage)
			currentImage = nil
		}
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow long lines in embedded scripts if needed.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for scanner.Scan() {
		rawLine := scanner.Text()
		trimmed := strings.TrimSpace(rawLine)
		indent := countLeadingSpaces(rawLine)

		if inBlockScalar {
			if trimmed == "" || indent > blockScalarOwner {
				continue
			}
			inBlockScalar = false
		}

		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == "..." {
			continue
		}

		cleanLine := stripYAMLComment(rawLine)
		cleanTrimmed := strings.TrimSpace(cleanLine)
		if cleanTrimmed == "" {
			continue
		}

		if strings.Contains(strings.ToLower(cleanTrimmed), "docker.sock") {
			m.hasDockerReference = true
		}

		// Close active list when dedented back to or above the list owner key.
		if activeListKey != "" && indent <= activeListIndent && !strings.HasPrefix(cleanTrimmed, "-") {
			flushImage()
			activeListKey = ""
		}

		// Handle list items under mounts or images.
		if activeListKey == "mounts" && indent >= activeListIndent {
			if strings.HasPrefix(cleanTrimmed, "-") {
				m.mountsNonEmpty = true
			}
			continue
		}

		if activeListKey == "images" && indent >= activeListIndent {
			itemText := cleanTrimmed
			if strings.HasPrefix(itemText, "-") {
				flushImage()
				currentImage = &parsedImage{}
				itemText = strings.TrimSpace(strings.TrimPrefix(itemText, "-"))
				if itemText == "" {
					continue
				}
			}
			if currentImage != nil {
				if k, v, ok := splitKeyValue(itemText); ok {
					assignImageField(currentImage, k, unquoteYAMLScalar(v))
				}
			}
			continue
		}

		// Ignore list items belonging to other sections (provision, probes, portForwards, etc.)
		// while still tracking block scalars inside them (e.g. `script: |`).
		if strings.HasPrefix(cleanTrimmed, "-") {
			afterDash := strings.TrimSpace(strings.TrimPrefix(cleanTrimmed, "-"))
			if _, val, ok := splitKeyValue(afterDash); ok && isBlockScalarIndicator(val) {
				inBlockScalar = true
				blockScalarOwner = indent
			}
			continue
		}

		key, val, ok := splitKeyValue(cleanTrimmed)
		if !ok {
			continue
		}

		// Pop frames at greater or equal indentation.
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}

		fullKey := key
		if len(stack) > 0 {
			parts := make([]string, 0, len(stack)+1)
			for _, f := range stack {
				parts = append(parts, f.key)
			}
			parts = append(parts, key)
			fullKey = strings.Join(parts, ".")
		}

		m.presentKeys[fullKey] = true

		if isBlockScalarIndicator(val) {
			inBlockScalar = true
			blockScalarOwner = indent
			continue
		}

		if fullKey == "mounts" {
			m.mountsPresent = true
			switch {
			case val == "[]":
				// Explicitly empty inline list.
			case val == "":
				// Block list may follow on subsequent lines.
				activeListKey = "mounts"
				activeListIndent = indent
			default:
				// Any inline non-empty mount specification.
				m.mountsNonEmpty = true
			}
			stack = append(stack, indentFrame{indent: indent, key: key})
			continue
		}

		if fullKey == "images" {
			if val == "" {
				activeListKey = "images"
				activeListIndent = indent
			}
			stack = append(stack, indentFrame{indent: indent, key: key})
			continue
		}

		if val == "" {
			stack = append(stack, indentFrame{indent: indent, key: key})
			continue
		}

		m.scalars[fullKey] = unquoteYAMLScalar(val)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan lima manifest: %w", err)
	}

	flushImage()
	return m, nil
}

func assignImageField(img *parsedImage, key, val string) {
	switch key {
	case "location":
		img.location = val
	case "arch":
		img.arch = val
	case "digest":
		img.digest = val
	}
}

func countLeadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else {
			break
		}
	}
	return n
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && c == '\\' {
			escaped = true
			continue
		}
		if !inDouble && c == '\'' {
			inSingle = !inSingle
			continue
		}
		if !inSingle && c == '"' {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && c == '#' {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func splitKeyValue(s string) (key, val string, ok bool) {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(s[:idx])
	if key == "" || strings.ContainsAny(key, " \t\"'") {
		return "", "", false
	}
	val = strings.TrimSpace(s[idx+1:])
	return key, val, true
}

func unquoteYAMLScalar(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

func isBlockScalarIndicator(val string) bool {
	switch val {
	case "|", "|-", "|+", ">", ">-", ">+":
		return true
	default:
		return false
	}
}
