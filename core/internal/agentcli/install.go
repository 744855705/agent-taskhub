package agentcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

// InstallAction describes what InstallBinaryIdempotent did.
type InstallAction string

const (
	// InstallActionInstalled means the target binary did not exist before.
	InstallActionInstalled InstallAction = "installed"
	// InstallActionUpgraded means an older target binary was replaced in place.
	InstallActionUpgraded InstallAction = "upgraded"
	// InstallActionSkipped means the installed binary was same or newer.
	InstallActionSkipped InstallAction = "skipped"
)

// InstallResult reports the outcome of an idempotent binary install.
type InstallResult struct {
	Action           InstallAction `json:"action"`
	TargetPath       string        `json:"target_path"`
	SourcePath       string        `json:"source_path"`
	SourceVersion    string        `json:"source_version"`
	PreviousVersion  string        `json:"previous_version,omitempty"`
	InstalledVersion string        `json:"installed_version"`
}

type parsedVersion struct {
	numbers []int
	pre     []string
}

func parseVersion(raw string) (parsedVersion, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedVersion{}, fmt.Errorf("%w: empty version", ErrInvalidVersion)
	}
	if trimmed[0] == 'v' || trimmed[0] == 'V' {
		if len(trimmed) > 1 && trimmed[1] >= '0' && trimmed[1] <= '9' {
			trimmed = trimmed[1:]
		}
	}
	if plus := strings.Index(trimmed, "+"); plus >= 0 {
		trimmed = trimmed[:plus]
		if trimmed == "" {
			return parsedVersion{}, fmt.Errorf("%w: %q has empty core version", ErrInvalidVersion, raw)
		}
	}
	var pre []string
	if dash := strings.Index(trimmed, "-"); dash >= 0 {
		preRaw := trimmed[dash+1:]
		trimmed = trimmed[:dash]
		if preRaw == "" {
			return parsedVersion{}, fmt.Errorf("%w: %q has empty pre-release", ErrInvalidVersion, raw)
		}
		pre = strings.Split(preRaw, ".")
		for _, identifier := range pre {
			if identifier == "" {
				return parsedVersion{}, fmt.Errorf("%w: %q has empty pre-release identifier", ErrInvalidVersion, raw)
			}
			for _, r := range identifier {
				if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
					return parsedVersion{}, fmt.Errorf("%w: %q has invalid pre-release character %q", ErrInvalidVersion, raw, r)
				}
			}
		}
	}
	if trimmed == "" {
		return parsedVersion{}, fmt.Errorf("%w: %q has empty core version", ErrInvalidVersion, raw)
	}
	parts := strings.Split(trimmed, ".")
	numbers := make([]int, len(parts))
	for i, part := range parts {
		if part == "" {
			return parsedVersion{}, fmt.Errorf("%w: %q has an empty numeric segment", ErrInvalidVersion, raw)
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return parsedVersion{}, fmt.Errorf("%w: %q has a non-numeric segment", ErrInvalidVersion, raw)
			}
		}
		number, err := strconv.Atoi(part)
		if err != nil {
			return parsedVersion{}, fmt.Errorf("%w: %q segment %q is out of range", ErrInvalidVersion, raw, part)
		}
		numbers[i] = number
	}
	return parsedVersion{numbers: numbers, pre: pre}, nil
}

// CompareVersions compares two version strings. It returns -1 when a < b, 0
// when equal and 1 when a > b. Leading "v" and build metadata are ignored;
// pre-release versions sort before the corresponding release.
func CompareVersions(a, b string) (int, error) {
	av, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	bv, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	return compareParsedVersions(av, bv), nil
}

func compareParsedVersions(av, bv parsedVersion) int {
	length := len(av.numbers)
	if len(bv.numbers) > length {
		length = len(bv.numbers)
	}
	for i := 0; i < length; i++ {
		a := 0
		if i < len(av.numbers) {
			a = av.numbers[i]
		}
		b := 0
		if i < len(bv.numbers) {
			b = bv.numbers[i]
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
	}
	if len(av.pre) == 0 && len(bv.pre) == 0 {
		return 0
	}
	if len(av.pre) == 0 {
		return 1
	}
	if len(bv.pre) == 0 {
		return -1
	}
	preLength := len(av.pre)
	if len(bv.pre) > preLength {
		preLength = len(bv.pre)
	}
	for i := 0; i < preLength; i++ {
		if i >= len(av.pre) {
			return -1
		}
		if i >= len(bv.pre) {
			return 1
		}
		comparison := comparePrereleaseIdentifier(av.pre[i], bv.pre[i])
		if comparison != 0 {
			return comparison
		}
	}
	return 0
}

func comparePrereleaseIdentifier(a, b string) int {
	aNumeric := allDigits(a)
	bNumeric := allDigits(b)
	switch {
	case aNumeric && bNumeric:
		aTrim := strings.TrimLeft(a, "0")
		bTrim := strings.TrimLeft(b, "0")
		if len(aTrim) != len(bTrim) {
			if len(aTrim) < len(bTrim) {
				return -1
			}
			return 1
		}
		return strings.Compare(aTrim, bTrim)
	case aNumeric:
		return -1
	case bNumeric:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func requireExistingFile(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path is empty", ErrInvalidBinary)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %q: %v", ErrInvalidBinary, rawPath, err)
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("%w: stat %q: %v", ErrInvalidBinary, abs, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrInvalidBinary, abs)
	}
	return abs, nil
}

func resolveTargetBinaryPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: target path is empty", ErrInvalidBinary)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %q: %v", ErrInvalidBinary, rawPath, err)
	}
	return filepath.Clean(abs), nil
}

// detectInstalledVersion asks the installed binary itself for its version, so
// idempotent installs never rely on a sidecar file that could drift.
func detectInstalledVersion(targetPath string) (string, error) {
	for _, args := range [][]string{{"version"}, {"--version"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, targetPath, args...)
		procutil.HideWindow(cmd)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		if err != nil {
			continue
		}
		if version, ok := extractVersion(stdout.String()); ok {
			return version, nil
		}
		if version, ok := extractVersion(stderr.String()); ok {
			return version, nil
		}
	}
	return "", fmt.Errorf("%w: %q did not report a version via 'version' or '--version'", ErrInstalledVersionUnknown, targetPath)
}

func extractVersion(text string) (string, bool) {
	for _, field := range strings.Fields(text) {
		candidate := strings.Trim(field, "()[]{}:,;\"'")
		if candidate == "" {
			continue
		}
		if _, err := parseVersion(candidate); err == nil {
			return candidate, true
		}
	}
	return "", false
}

func filesEqual(a, b string) (bool, error) {
	aInfo, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bInfo, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if aInfo.Size() != bInfo.Size() {
		return false, nil
	}
	aHash, err := fileSHA256(a)
	if err != nil {
		return false, err
	}
	bHash, err := fileSHA256(b)
	if err != nil {
		return false, err
	}
	return aHash == bHash, nil
}

func fileSHA256(path string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	file, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return zero, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], hasher.Sum(nil))
	return sum, nil
}

func installBinaryAtomic(srcPath, dstPath string) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("agentcli: create install dir %q: %v", dir, err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("agentcli: open source binary %q: %v", srcPath, err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dstPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("agentcli: create temp file in %q: %v", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: chmod temp binary: %v", err)
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: copy %q to %q: %v", srcPath, dstPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("agentcli: sync %q: %v", dstPath, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("agentcli: close %q: %v", dstPath, err)
	}
	if err := replaceFile(tmpName, dstPath); err != nil {
		cleanup()
		return err
	}
	return nil
}

// InstallBinaryIdempotent installs srcBin at targetBin unless targetBin already
// exists with the same or a newer version. Upgrades replace the binary
// atomically and preserve every configuration and credential file.
func InstallBinaryIdempotent(srcBin, targetBin, newVersion string) (InstallResult, error) {
	newVersion = strings.TrimSpace(newVersion)
	if _, err := parseVersion(newVersion); err != nil {
		return InstallResult{}, err
	}
	srcPath, err := requireExistingFile(srcBin)
	if err != nil {
		return InstallResult{}, err
	}
	dstPath, err := resolveTargetBinaryPath(targetBin)
	if err != nil {
		return InstallResult{}, err
	}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return InstallResult{}, fmt.Errorf("%w: stat %q: %v", ErrInvalidBinary, srcPath, err)
	}
	result := InstallResult{
		TargetPath:    dstPath,
		SourcePath:    srcPath,
		SourceVersion: newVersion,
	}
	dstInfo, statErr := os.Stat(dstPath)
	switch {
	case statErr == nil:
		if dstInfo.IsDir() {
			return InstallResult{}, fmt.Errorf("%w: target %q is a directory", ErrInvalidBinary, dstPath)
		}
		if os.SameFile(srcInfo, dstInfo) {
			return InstallResult{}, fmt.Errorf("%w: source and target are the same file", ErrInvalidBinary)
		}
	case os.IsNotExist(statErr):
		if err := installBinaryAtomic(srcPath, dstPath); err != nil {
			return InstallResult{}, err
		}
		result.Action = InstallActionInstalled
		result.InstalledVersion = newVersion
		return result, nil
	default:
		return InstallResult{}, fmt.Errorf("agentcli: stat target %q: %v", dstPath, statErr)
	}

	installed, detectErr := detectInstalledVersion(dstPath)
	if detectErr != nil {
		same, hashErr := filesEqual(srcPath, dstPath)
		if hashErr == nil && same {
			result.Action = InstallActionSkipped
			result.InstalledVersion = newVersion
			result.PreviousVersion = newVersion
			return result, nil
		}
		return InstallResult{}, fmt.Errorf("%w: %q: %v", ErrInstalledVersionUnknown, dstPath, detectErr)
	}
	result.PreviousVersion = installed
	comparison, err := CompareVersions(installed, newVersion)
	if err != nil {
		return InstallResult{}, fmt.Errorf("%w: installed %q, package %q", ErrInstalledVersionUnknown, installed, newVersion)
	}
	if comparison >= 0 {
		result.Action = InstallActionSkipped
		result.InstalledVersion = installed
		return result, nil
	}
	if err := installBinaryAtomic(srcPath, dstPath); err != nil {
		return InstallResult{}, err
	}
	result.Action = InstallActionUpgraded
	result.InstalledVersion = newVersion
	return result, nil
}

// UninstallBinaryIdempotent removes targetBin if present. Configuration and
// credentials live outside the binary and are never touched. The boolean
// reports whether a file was actually removed.
func UninstallBinaryIdempotent(targetBin string) (bool, error) {
	dstPath, err := resolveTargetBinaryPath(targetBin)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(dstPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("agentcli: stat %q: %v", dstPath, err)
	}
	if info.IsDir() {
		return false, fmt.Errorf("%w: %q is a directory", ErrInvalidBinary, dstPath)
	}
	if err := os.Remove(dstPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("agentcli: remove %q: %v", dstPath, err)
	}
	return true, nil
}
