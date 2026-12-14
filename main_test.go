package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const testToken = "test-token-0123456789"

type testEnv struct {
	t       *testing.T
	base    string // server URL without credentials
	root    string // REPO_ROOT
	home    string // isolated HOME for the git CLI
	chunked atomic.Bool
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	sum := sha256.Sum256([]byte(testToken))
	e := &testEnv{t: t, root: t.TempDir(), home: t.TempDir()}
	s, err := newServer(e.root, []token{{"laptop", sum[:]}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slices.Contains(r.TransferEncoding, "chunked") {
			e.chunked.Store(true)
		}
		s.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	e.base = ts.URL
	return e
}

// url returns the repository URL authenticated with the given token.
func (e *testEnv) url(token, repo string) string {
	return strings.Replace(e.base, "http://", "http://laptop:"+token+"@", 1) + "/" + repo
}

// git runs the git CLI in dir with an isolated environment.
func (e *testEnv) git(dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + e.home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *testEnv) mustGit(dir string, args ...string) string {
	e.t.Helper()
	out, err := e.git(dir, nil, args...)
	if err != nil {
		e.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

// workRepo creates a local repository with one commit containing file=content.
func (e *testEnv) workRepo(file string, content []byte) string {
	e.t.Helper()
	dir := e.t.TempDir()
	e.mustGit(dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, file), content, 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.mustGit(dir, "add", ".")
	e.mustGit(dir, "commit", "-q", "-m", "init")
	return dir
}

func TestRejectsMissingAndWrongToken(t *testing.T) {
	e := newTestEnv(t)
	work := e.workRepo("a.txt", []byte("a"))

	if out, err := e.git(work, nil, "push", e.base+"/demo.git", "main"); err == nil {
		t.Fatalf("push without token succeeded:\n%s", out)
	}
	if out, err := e.git(work, nil, "push", e.url("wrong", "demo.git"), "main"); err == nil {
		t.Fatalf("push with wrong token succeeded:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(e.root, "demo.git")); !os.IsNotExist(err) {
		t.Fatalf("repository created without valid token (stat err: %v)", err)
	}
}

func TestPushAutoCreatesAndClones(t *testing.T) {
	e := newTestEnv(t)
	work := e.workRepo("a.txt", []byte("hello"))
	head := e.mustGit(work, "rev-parse", "HEAD")

	e.mustGit(work, "push", "-q", e.url(testToken, "demo.git"), "main")
	if got := e.mustGit("", "--git-dir", filepath.Join(e.root, "demo.git"), "rev-parse", "--is-bare-repository", "main"); got != "true\n"+head {
		t.Fatalf("server repo: got %q, want bare repo with main at %s", got, head)
	}

	for _, repo := range []string{"demo.git", "demo"} {
		dst := filepath.Join(t.TempDir(), "clone")
		e.mustGit("", "clone", "-q", e.url(testToken, repo), dst)
		if got := e.mustGit(dst, "rev-parse", "HEAD"); got != head {
			t.Errorf("clone of /%s: HEAD %s, want %s", repo, got, head)
		}
	}

	out, err := e.git("", []string{"GIT_TRACE_PACKET=1"}, "ls-remote", e.url(testToken, "demo.git"))
	if err != nil || !strings.Contains(out, "version 2") {
		t.Errorf("ls-remote did not negotiate protocol v2 (err %v):\n%s", err, out)
	}
}

func TestForcePushKeepsReflog(t *testing.T) {
	e := newTestEnv(t)
	work := e.workRepo("a.txt", []byte("v1"))
	old := e.mustGit(work, "rev-parse", "HEAD")
	e.mustGit(work, "push", "-q", e.url(testToken, "demo.git"), "main")

	e.mustGit(work, "commit", "-q", "--amend", "-m", "rewritten")
	e.mustGit(work, "push", "-q", "--force", e.url(testToken, "demo.git"), "main")

	reflog := e.mustGit("", "--git-dir", filepath.Join(e.root, "demo.git"), "log", "-g", "--format=%H %gn", "refs/heads/main")
	if !strings.Contains(reflog, old+" laptop") {
		t.Fatalf("server reflog lacks overwritten commit %s pushed by laptop:\n%s", old, reflog)
	}
}

func TestChunkedPush(t *testing.T) {
	e := newTestEnv(t)
	content := make([]byte, 2<<20) // random data does not compress below postBuffer
	rand.Read(content)
	work := e.workRepo("big.bin", content)

	e.mustGit(work, "-c", "http.postBuffer=65536", "push", "-q", e.url(testToken, "big.git"), "main")
	if !e.chunked.Load() {
		t.Fatal("push did not use a chunked request body; test does not cover chunked transfer")
	}

	dst := filepath.Join(t.TempDir(), "clone")
	e.mustGit("", "clone", "-q", e.url(testToken, "big.git"), dst)
	got, err := os.ReadFile(filepath.Join(dst, "big.bin"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("cloned big.bin differs from pushed content (err %v)", err)
	}
}

func TestHTTPResponses(t *testing.T) {
	e := newTestEnv(t)

	res, err := http.Get(e.base + "/demo.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") == "" {
		t.Errorf("no credentials: status %d, WWW-Authenticate %q; want 401 with challenge",
			res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}

	for _, p := range []string{
		"/",
		"/.hidden/info/refs",
		"/a%2F..%2Fb/info/refs?service=git-receive-pack",
		"/demo.git/../x/info/refs",
		"//demo.git/info/refs",
	} {
		req, _ := http.NewRequest(http.MethodGet, e.base+p, nil)
		req.SetBasicAuth("laptop", testToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, res.StatusCode)
		}
	}
	if entries, _ := os.ReadDir(e.root); len(entries) != 0 {
		t.Errorf("invalid paths created entries in root: %v", entries)
	}
}

func TestParseTokens(t *testing.T) {
	sum := sha256.Sum256([]byte("x"))
	h := hex.EncodeToString(sum[:])

	tokens, err := parseTokens("laptop:" + h + ", desktop:" + h + "\n phone:" + h)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tk := range tokens {
		names = append(names, tk.name)
	}
	if !slices.Equal(names, []string{"laptop", "desktop", "phone"}) {
		t.Errorf("names = %v", names)
	}

	for _, raw := range []string{
		"",
		" , \n",
		"rawsecretvalue",
		":" + h,
		"laptop:abc",
		"laptop:" + strings.Repeat("z", 64),
		"laptop:" + h + ",broken",
	} {
		_, err := parseTokens(raw)
		if err == nil {
			t.Errorf("parseTokens(%q) succeeded, want error", raw)
		} else if strings.Contains(err.Error(), "rawsecretvalue") {
			t.Errorf("error leaks entry content: %v", err)
		}
	}
}
