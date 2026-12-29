package agentcli

import (
	"context"
	"fmt"
	"strings"
)

// authConfigValue builds the command-line-only git config value used for
// Node Token authentication. Passing it via -c keeps the token out of
// .git/config, remotes and the environment.
func authConfigValue(token string) string {
	return "http.extraHeader=Authorization: Bearer " + token
}

func redactSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "***")
}

// redactedGitFailure formats a git failure without leaking the Node Token that
// may appear in command arguments or git diagnostics.
func redactedGitFailure(result gitResult, action, dir, secret string) error {
	args := make([]string, len(result.args))
	for i, arg := range result.args {
		args[i] = redactSecret(arg, secret)
	}
	detail := redactSecret(result.detail(), secret)
	return fmt.Errorf("agentcli: %s failed in %q (git %s): %s", action, dir, strings.Join(args, " "), detail)
}

func validateLocalRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: local ref is empty", ErrInvalidRef)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: local ref %q must not start with '-'", ErrInvalidRef, ref)
	}
	if strings.ContainsAny(ref, " \t\r\n:") {
		return fmt.Errorf("%w: local ref %q contains whitespace or ':'", ErrInvalidRef, ref)
	}
	if ref == "HEAD" {
		return nil
	}
	if isHexObjectID(ref) {
		return nil
	}
	return validateBranchName(ref)
}

func validateRemoteRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: remote ref is empty", ErrInvalidRef)
	}
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: remote ref %q must be a full ref starting with refs/", ErrInvalidRef, ref)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: remote ref %q must not start with '-'", ErrInvalidRef, ref)
	}
	return validateBranchName(ref)
}

func isHexObjectID(value string) bool {
	if len(value) < 7 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// PushExplicitRef pushes localRef to remoteRef on hubGitURL using an explicit
// URL and refspec with the Node Token supplied only via -c http.extraHeader. It
// never modifies .git/config, remotes, origin or hooks.
func PushExplicitRef(ctx context.Context, repoDir, hubGitURL, token, localRef, remoteRef string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, abs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, abs)
	}
	hubGitURL, err = validateRemoteURL(hubGitURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	localRef = strings.TrimSpace(localRef)
	remoteRef = strings.TrimSpace(remoteRef)
	if err := validateLocalRef(localRef); err != nil {
		return err
	}
	if err := validateRemoteRef(remoteRef); err != nil {
		return err
	}
	args := make([]string, 0, 7)
	if token != "" {
		args = append(args, "-c", authConfigValue(token))
	}
	args = append(args, "push", "--porcelain", hubGitURL, localRef+":"+remoteRef)
	result := runGit(ctx, abs, args...)
	if !result.ok() {
		return redactedGitFailure(result, "explicit push", abs, token)
	}
	return nil
}
