// Command git-server serves bare git repositories over smart HTTP.
// It checks a per-machine token, then hands the request to native
// `git http-backend`, which does all protocol work.
package main

import (
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type token struct {
	name string
	hash []byte
}

type server struct {
	root    string
	git     string
	tokens  []token
	backend cgi.Handler
}

func main() {
	tokens, err := parseTokens(os.Getenv("AUTH_TOKENS"))
	if err != nil {
		log.Fatal(err)
	}
	root, err := filepath.Abs(cmp.Or(os.Getenv("REPO_ROOT"), "/repos"))
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		log.Fatal(err)
	}
	s, err := newServer(root, tokens)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: ":8080", Handler: s, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("serving %s on :8080 for %d token(s)", root, len(tokens))
	log.Fatal(srv.ListenAndServe())
}

// parseTokens reads entries of the form name:<sha256 hex of the token>,
// separated by commas or whitespace.
func parseTokens(raw string) ([]token, error) {
	entries := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(entries) == 0 {
		return nil, errors.New("AUTH_TOKENS is empty")
	}
	tokens := make([]token, 0, len(entries))
	for i, entry := range entries {
		name, hexHash, ok := strings.Cut(entry, ":")
		hash, err := hex.DecodeString(hexHash)
		if !ok || name == "" || err != nil || len(hash) != sha256.Size {
			// The entry itself is not logged: it may be a raw token pasted by mistake.
			return nil, fmt.Errorf("AUTH_TOKENS entry %d: want name:<64 hex chars of sha256>", i+1)
		}
		tokens = append(tokens, token{name, hash})
	}
	return tokens, nil
}

func newServer(root string, tokens []token) (*server, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, err
	}
	return &server{
		root:   root,
		git:    git,
		tokens: tokens,
		backend: cgi.Handler{
			Path: git,
			Args: []string{"http-backend"},
			Root: "/",
			Env: []string{
				"GIT_PROJECT_ROOT=" + root,
				"GIT_HTTP_EXPORT_ALL=1",
				"GIT_CONFIG_COUNT=3",
				"GIT_CONFIG_KEY_0=safe.directory",
				"GIT_CONFIG_VALUE_0=*",
				"GIT_CONFIG_KEY_1=uploadpack.allowFilter",
				"GIT_CONFIG_VALUE_1=true",
				// Bare repos keep no reflog by default; with one, commits dropped
				// by a force-push stay recoverable until gc expires them (30 days).
				"GIT_CONFIG_KEY_2=core.logAllRefUpdates",
				"GIT_CONFIG_VALUE_2=true",
			},
		},
	}, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, ok := s.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	repo, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if path.Clean(r.URL.Path) != r.URL.Path || !validName.MatchString(repo) {
		http.NotFound(w, r)
		return
	}

	if r.Method == http.MethodGet && rest == "info/refs" && r.URL.Query().Get("service") == "git-receive-pack" {
		if err := s.ensureRepo(strings.TrimSuffix(repo, ".git") + ".git"); err != nil {
			log.Printf("create %s: %v", repo, err)
			http.Error(w, "cannot create repository", http.StatusInternalServerError)
			return
		}
	}

	r = r.Clone(r.Context())
	r.Header.Del("Authorization") // keep the token out of the CGI environment
	// net/http/cgi refuses chunked bodies, which git uses for large pushes.
	// Without the marker the de-chunked body still streams to stdin, and
	// http-backend reads to EOF when CONTENT_LENGTH is absent.
	r.TransferEncoding = nil

	backend := s.backend
	backend.Env = append(slices.Clip(backend.Env), "REMOTE_USER="+user)
	backend.ServeHTTP(w, r)
}

// authenticate returns the name of the token matching the Basic auth password.
func (s *server) authenticate(r *http.Request) (string, bool) {
	_, password, ok := r.BasicAuth()
	if !ok {
		return "", false
	}
	sum := sha256.Sum256([]byte(password))
	name := ""
	for _, t := range s.tokens {
		if subtle.ConstantTimeCompare(sum[:], t.hash) == 1 {
			name = t.name
		}
	}
	return name, name != ""
}

// ensureRepo creates the bare repository dir below the root if it is missing.
func (s *server) ensureRepo(dir string) error {
	dir = filepath.Join(s.root, dir)
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := exec.Command(s.git, "init", "--bare", "--quiet", "--initial-branch=main", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}
