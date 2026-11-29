package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ⛔ prwait NEVER RUNS gh. Two layers, because each alone can be fooled.
//
// (a) No non-test source imports os/exec, so no spelling of "run a program"
// exists in the binary at all.
func TestNoSourceImportsOsExec(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		n++
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			if im.Path.Value == `"os/exec"` {
				t.Errorf("%s imports os/exec", f)
			}
		}
	}
	if n < 5 {
		t.Fatalf("only %d sources were read; the scan could not see the package", n)
	}
}

// (b) A prwait run with a trap `gh` first on PATH and no GH_TOKEN never wakes
// the trap, on the pull request, branch, run and quota paths alike.
func TestPrwaitNeverRunsGh(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := "gh"
	if os.PathSeparator == '\\' {
		name = "gh.exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	env := []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TRAP_MARKER=" + marker, "GH_TOKEN=", "GITHUB_TOKEN=",
	}
	for _, c := range []struct{ mode, target string }{
		{"green", "a/b#1"}, {"green", "a/b@main"}, {"green", "a/b!7"}, {"spent", "a/b#1"},
	} {
		r := runMain(t, c.mode, env, c.target)
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s %s ran gh (exit %d)", c.mode, c.target, r.code)
		}
		if c.mode == "green" && r.code != 0 {
			t.Errorf("%s: exit %d; stdout %q stderr %q", c.target, r.code, r.stdout, r.stderr)
		}
		if c.mode == "spent" && r.code != quotaStatus {
			t.Errorf("exit %d, want the quota status", r.code)
		}
	}
}

// -gh is accepted and ignored, with a word about it, so callers that still pass
// it keep working and learn why it does nothing.
func TestTheGhFlagIsIgnoredWithAWarning(t *testing.T) {
	r := runMain(t, "green", nil, "-gh", "/nonexistent/gh", "a/b#1")
	if r.code != 0 {
		t.Fatalf("exit %d; stderr %q", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "-gh is ignored") {
		t.Errorf("no warning: %q", r.stderr)
	}
}

// The token travels in the Authorization header and nowhere else: not in a
// URL, not in a body, not in an error, not in what prwait prints.
func TestTheTokenTravelsInTheAuthorizationHeaderOnly(t *testing.T) {
	f := newFakeGitHub(t, "green")
	c := f.client()
	for _, target := range []pr{{Repo: "a/b", Number: 1}, {Repo: "a/b", Branch: "main"}, {Repo: "a/b", Run: 3}} {
		if _, err := apiFetcher(c)(target); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
	}
	if _, err := c.budget()(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	bad, inURL := f.badAuth, f.tokenInURL
	f.mu.Unlock()
	if len(bad) != 0 {
		t.Errorf("requests without the bearer token: %q", bad)
	}
	if len(inURL) != 0 {
		t.Errorf("the token appeared in a URL or body: %q", inURL)
	}

	// An error carries GitHub's words, never the credential.
	g := newFakeGitHub(t, "fail")
	_, err := apiFetcher(g.client())(pr{Repo: "a/b", Number: 1})
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("error %v", err)
	}
	r := runMain(t, "red", nil, "a/b#1")
	if strings.Contains(r.stdout+r.stderr, testToken) {
		t.Errorf("the token was printed: %q %q", r.stdout, r.stderr)
	}
}

func TestTheClientRefusesWhatCouldLeakTheToken(t *testing.T) {
	tf := tokenFile(t)
	for _, base := range []string{
		"http://example.com", "https://example.com", "https://evil.test:443", "ftp://127.0.0.1", "https://user:pw@api.github.com",
		"https://api.github.com/?x=1", "https://api.github.com/#f", "",
	} {
		c, err := newAPIClient(base, tf, "")
		if err == nil {
			t.Errorf("%q was accepted: %+v", base, c)
		} else if strings.Contains(err.Error(), testToken) {
			t.Errorf("%q: the error carries the token: %v", base, err)
		}
	}
	for _, base := range []string{"http://127.0.0.1:8080", "https://api.github.com"} {
		if _, err := newAPIClient(base, tf, ""); err != nil {
			t.Errorf("%q refused: %v", base, err)
		}
	}
	dir := t.TempDir()
	if _, err := newAPIClient("https://api.github.com", filepath.Join(dir, "absent"), ""); err == nil {
		t.Error("a missing token file was accepted")
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newAPIClient("https://api.github.com", empty, ""); err == nil {
		t.Error("an empty token file was accepted")
	}
}

// More than one page of checks is all judged: a list cut at 100 would pass on
// the first hundred and miss the red one after them.
func TestEveryPageOfChecksIsJudged(t *testing.T) {
	f := newFakeGitHub(t, "ok")
	var first []string
	for i := 0; i < 100; i++ {
		first = append(first, greenCheck)
	}
	f.rollup = [][]string{first, {greenCheck, redCheck}}
	p, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rollup) != 102 {
		t.Fatalf("%d checks read, want 102", len(p.Rollup))
	}
	if v, _ := assess(p, 1); v != failed {
		t.Errorf("the red check on page 2 was not judged: %v", v)
	}
}

func TestAHeadThatMovesBetweenPagesIsAnError(t *testing.T) {
	f := newFakeGitHub(t, "ok")
	f.rollup = [][]string{{greenCheck}, {greenCheck}}
	f.moveHead = true
	if _, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1}); err == nil {
		t.Fatal("two pages of two commits were stitched into one verdict")
	}
}

func TestAMissingPullRequestIsAnError(t *testing.T) {
	f := newFakeGitHub(t, "notfound")
	if _, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1}); err == nil {
		t.Fatal("a null pull request was judged")
	}
}

// Every way GitHub says "slow down" must reach classifyQuota as a quota, so the
// exit status is the quota's and the wait backs off instead of failing.
func TestEveryRefusalForQuotaIsClassifiedAsQuota(t *testing.T) {
	for _, mode := range []string{"quota", "rl429", "rl403"} {
		f := newFakeGitHub(t, mode)
		_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
		if err == nil {
			t.Fatalf("%s: no error", mode)
		}
		if q := classifyQuota(err, nil); q.kind == notQuota {
			t.Errorf("%s: %v was not classified as a quota", mode, err)
		}
	}
	// And a plain failure is not one.
	f := newFakeGitHub(t, "fail")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if q := classifyQuota(err, nil); q.kind != notQuota {
		t.Errorf("a not-found was classified as a quota: %v", err)
	}
}

// A resource GitHub does not report is an error, never a zero budget.
func TestAMissingBudgetResourceIsAnError(t *testing.T) {
	f := newFakeGitHub(t, "norate")
	b, err := f.client().budget()()
	if err == nil {
		t.Fatalf("a missing graphql budget was read as %+v", b)
	}
	if !strings.Contains(err.Error(), "graphql") {
		t.Errorf("the error does not name the missing resource: %v", err)
	}
}
