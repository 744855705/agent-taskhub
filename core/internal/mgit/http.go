package mgit

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

var (
	// ErrUnauthorized signals that a Managed Git request has no valid
	// credentials; the HTTP handler answers 401.
	ErrUnauthorized = errors.New("mgit: unauthorized")
	// ErrForbidden signals that authenticated credentials may not touch the
	// requested repository; the HTTP handler answers 403.
	ErrForbidden = errors.New("mgit: forbidden")
)

const (
	// EnvNodeID, EnvRole, EnvGroupID and EnvTaskID are exported to the
	// git-http-backend process and therefore inherited by the pre-receive
	// hook. The hook command uses them to bind a push to an executor identity.
	EnvNodeID  = "TASKHUB_GIT_NODE_ID"
	EnvRole    = "TASKHUB_GIT_ROLE"
	EnvGroupID = "TASKHUB_GIT_GROUP_ID"
	EnvTaskID  = "TASKHUB_GIT_TASK_ID"
)

// AuthIdentity describes the authenticated caller of a Managed Git request and
// the identity that the HTTP handler propagates to the pre-receive hook.
type AuthIdentity struct {
	NodeID  string
	Role    string
	GroupID string
	TaskID  string
	// Env carries additional environment variables for the hook (for example
	// merge-grant metadata). Reserved identity keys are overwritten by the
	// handler, and CGI keys (PATH_INFO, GIT_PROJECT_ROOT, ...) cannot be
	// overridden.
	Env map[string]string
}

// AuthFunc authenticates a Managed Git request for repoID before any
// repository access happens. Returning ErrUnauthorized (or any error other than
// ErrForbidden) yields 401; returning ErrForbidden yields 403. A nil identity
// with a nil error allows anonymous access (for example anonymous fetch).
type AuthFunc func(r *http.Request, repoID string) (*AuthIdentity, error)

// NewHTTPHandler returns an http.Handler serving the Managed Git Smart HTTP
// endpoint. Requests are accepted at /git/<repo_id>.git/... (or at
// /<repo_id>.git/... when the handler is mounted with StripPrefix("/git/").
// Each request spawns `git http-backend` on demand; no daemon process is kept.
func NewHTTPHandler(store *Store, authFn AuthFunc) http.Handler {
	return &httpHandler{store: store, authFn: authFn}
}

type httpHandler struct {
	store  *Store
	authFn AuthFunc
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.store == nil || h.store.Root() == "" {
		http.Error(w, "managed git store unavailable", http.StatusInternalServerError)
		return
	}
	repoID, pathInfo, ok := parseManagedGitPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if h.authFn == nil {
		unauthorized(w)
		return
	}
	ident, err := h.authFn(r, repoID)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		unauthorized(w)
		return
	}

	if isReceivePackRequest(r, pathInfo) {
		// Pushes lazily initialize the bare repository.
		if _, err := h.store.EnsureRepo(r.Context(), repoID); err != nil {
			http.Error(w, "failed to initialize managed repository", http.StatusInternalServerError)
			return
		}
	} else if _, exists, err := h.store.hasRepo(repoID); err != nil {
		http.Error(w, "failed to inspect managed repository", http.StatusInternalServerError)
		return
	} else if !exists {
		http.NotFound(w, r)
		return
	}

	h.serveBackend(w, r, repoID, pathInfo, ident)
}

func (h *httpHandler) serveBackend(w http.ResponseWriter, r *http.Request, repoID, pathInfo string, ident *AuthIdentity) {
	cmd := exec.CommandContext(r.Context(), "git", "http-backend")
	cmd.Env = h.backendEnv(r, pathInfo, ident)
	cmd.Stdin = r.Body
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "failed to start git http-backend", http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, "failed to start git http-backend", http.StatusInternalServerError)
		return
	}

	reader := bufio.NewReaderSize(stdout, 32*1024)
	status := http.StatusOK
	headers := make(http.Header)
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			_ = cmd.Wait()
			http.Error(w, "git http-backend returned no response", http.StatusInternalServerError)
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		name, value, hasColon := strings.Cut(line, ":")
		if !hasColon {
			continue
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, "Status") {
			code, _, _ := strings.Cut(value, " ")
			if n, convErr := strconv.Atoi(code); convErr == nil && n >= 100 && n <= 999 {
				status = n
			}
			continue
		}
		headers.Add(name, value)
	}

	for name, values := range headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(status)

	if r.Method == http.MethodHead {
		_, _ = io.Copy(io.Discard, reader)
	} else {
		_, _ = io.Copy(w, reader)
	}
	_ = cmd.Wait()
}

// backendEnv builds the CGI environment for git http-backend. Identity values
// are propagated so the pre-receive hook can authenticate the push without
// trusting the client.
func (h *httpHandler) backendEnv(r *http.Request, pathInfo string, ident *AuthIdentity) []string {
	overrides := map[string]string{}
	if ident != nil {
		for key, value := range ident.Env {
			if validEnvKey(key) {
				overrides[key] = value
			}
		}
		overrides[EnvNodeID] = ident.NodeID
		overrides[EnvRole] = ident.Role
		overrides[EnvGroupID] = ident.GroupID
		overrides[EnvTaskID] = ident.TaskID
		if ident.NodeID != "" {
			overrides["REMOTE_USER"] = ident.NodeID
		}
	}

	core := map[string]string{
		"GIT_PROJECT_ROOT":    h.store.Root(),
		"GIT_HTTP_EXPORT_ALL": "1",
		"PATH_INFO":           pathInfo,
		"REQUEST_METHOD":      r.Method,
		"QUERY_STRING":        r.URL.RawQuery,
		"CONTENT_TYPE":        r.Header.Get("Content-Type"),
		"REMOTE_ADDR":         remoteHost(r.RemoteAddr),
		"SERVER_PROTOCOL":     r.Proto,
		"GATEWAY_INTERFACE":   "CGI/1.1",
		"SERVER_SOFTWARE":     "taskhub-mgit",
	}
	if r.ContentLength >= 0 {
		core["CONTENT_LENGTH"] = strconv.FormatInt(r.ContentLength, 10)
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" {
		core["HTTP_CONTENT_ENCODING"] = encoding
	}
	// Git protocol v2 negotiation is passed to git http-backend as GIT_PROTOCOL.
	if proto := r.Header.Get("Git-Protocol"); proto != "" {
		core["GIT_PROTOCOL"] = proto
	}
	for key, value := range core {
		overrides[key] = value
	}

	gitOverrides := map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	for key, value := range overrides {
		gitOverrides[key] = value
	}
	return envWith(os.Environ(), gitOverrides)
}

func remoteHost(remoteAddr string) string {
	if remoteAddr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		return host
	}
	return remoteAddr
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		case i > 0 && r >= 'a' && r <= 'z', i > 0 && r >= 'A' && r <= 'Z':
		default:
			return false
		}
	}
	return true
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="TaskHub Managed Git"`)
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

// isReceivePackRequest reports whether the request is part of a push
// (git-receive-pack) exchange.
func isReceivePackRequest(r *http.Request, pathInfo string) bool {
	if strings.HasSuffix(pathInfo, "/git-receive-pack") {
		return true
	}
	if strings.HasSuffix(pathInfo, "/info/refs") && r.URL.Query().Get("service") == "git-receive-pack" {
		return true
	}
	return false
}

// parseManagedGitPath extracts the repository id and the PATH_INFO passed to
// git http-backend from a request path.
func parseManagedGitPath(path string) (repoID, pathInfo string, ok bool) {
	p := path
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// The server mounts the handler under /git/; tolerate a handler mounted
	// with http.StripPrefix("/git/") as well.
	p = strings.TrimPrefix(p, "/git/")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", "", false
	}
	repoSeg := p
	rest := ""
	if slash := strings.IndexByte(p, '/'); slash >= 0 {
		repoSeg = p[:slash]
		rest = p[slash:]
	}
	if !strings.HasSuffix(repoSeg, ".git") {
		return "", "", false
	}
	repoID = strings.TrimSuffix(repoSeg, ".git")
	if err := ValidateRepoID(repoID); err != nil {
		return "", "", false
	}
	if !safeRestPath(rest) {
		return "", "", false
	}
	return repoID, "/" + repoID + ".git" + rest, true
}

// safeRestPath rejects traversal and separator tricks in the URL suffix.
func safeRestPath(rest string) bool {
	if rest == "" {
		return true
	}
	if !strings.HasPrefix(rest, "/") {
		return false
	}
	if strings.ContainsAny(rest, "\x00\\") {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	return true
}

// limitedBuffer keeps at most limit bytes written to it and discards the rest,
// so a noisy child process can never block or exhaust memory.
type limitedBuffer struct {
	buf   []byte
	limit int
}

const defaultStderrLimit = 64 * 1024

func (b *limitedBuffer) Write(p []byte) (int, error) {
	limit := b.limit
	if limit <= 0 {
		limit = defaultStderrLimit
	}
	if len(b.buf) < limit {
		remaining := limit - len(b.buf)
		if len(p) < remaining {
			remaining = len(p)
		}
		b.buf = append(b.buf, p[:remaining]...)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return string(b.buf)
}
