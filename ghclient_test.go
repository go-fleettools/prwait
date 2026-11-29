package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// rawClient is the token-file client against a server the test writes by hand,
// for the answers the fake GitHub has no mode for.
func rawClient(t *testing.T, h http.HandlerFunc) *apiClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := newAPIClient(srv.URL, tokenFile(t), "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustFail(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", what)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("%s: the error carries the token: %v", what, err)
	}
}

// A redirect loop ends, and a redirect to cleartext is refused before the token
// could follow it.
func TestRedirectsAreBoundedAndNeverGoToCleartext(t *testing.T) {
	loop := rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
	})
	_, _, err := loop.get("/a")
	mustFail(t, "loop", err)
	if !strings.Contains(err.Error(), "redirects") {
		t.Errorf("the loop ended for another reason: %v", err)
	}

	var hits int
	clear := rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "http://example.com/steal", http.StatusFound)
	})
	_, _, err = clear.get("/a")
	mustFail(t, "cleartext", err)
	if !strings.Contains(err.Error(), "cleartext") || hits != 1 {
		t.Errorf("hits %d, error %v", hits, err)
	}
}

func TestLocalhostIsALoopbackBase(t *testing.T) {
	if _, err := newAPIClient("http://localhost:9", tokenFile(t), ""); err != nil {
		t.Errorf("localhost refused: %v", err)
	}
	if _, err := newAPIClient("http://localhost.example.com", tokenFile(t), ""); err == nil {
		t.Error("a host merely starting with localhost was accepted")
	}
}

func TestScrubOfAnEmptyTokenLeavesTheTextAlone(t *testing.T) {
	if got := (&apiClient{}).scrub("abc"); got != "abc" {
		t.Errorf("scrub = %q", got)
	}
	if got := (&apiClient{token: "tok"}).scrub("a tok b"); got != "a <token> b" {
		t.Errorf("scrub = %q", got)
	}
}

func TestTransportFailuresAreErrorsWithoutTheToken(t *testing.T) {
	f := newFakeGitHub(t, "ok")
	c := f.client()
	// A path no request can be built from.
	_, _, err := c.get("/a\x7fb")
	mustFail(t, "bad path", err)
	if !strings.Contains(err.Error(), "control character") {
		t.Errorf("the request was refused for another reason: %v", err)
	}
	// A body shorter than it promised.
	short := rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short"))
	})
	_, _, err = short.get("/a")
	mustFail(t, "truncated body", err)
	// A server that is gone.
	gone := newFakeGitHub(t, "ok")
	gc := gone.client()
	gone.srv.Close()
	_, _, err = gc.get("/a")
	mustFail(t, "closed server", err)
}

func TestAnAnswerBeyondTheBoundIsRefused(t *testing.T) {
	big := rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(maxBody+1))
		_, _ = w.Write(make([]byte, maxBody+1))
	})
	_, _, err := big.get("/a")
	mustFail(t, "oversized", err)
	if !strings.Contains(err.Error(), "larger than") {
		t.Errorf("refused for another reason: %v", err)
	}
	exact := rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(maxBody))
		_, _ = w.Write(make([]byte, maxBody))
	})
	if _, _, err := exact.get("/a"); err != nil {
		t.Errorf("an answer at the bound was refused: %v", err)
	}
}

func TestGraphQLRefusesWhatItCannotSendOrRead(t *testing.T) {
	f := newFakeGitHub(t, "badpr")
	c := f.client()
	// Against a server that would ANSWER an empty request happily: the refusal
	// must come from the encoding, not from what the server makes of nothing.
	fine := prAnswer(t, `{}`)
	if _, err := fine.graphql("q", map[string]any{"x": make(chan int)}); err == nil {
		t.Error("a variable that cannot be encoded was sent")
	}
	if _, err := c.graphql("q", nil); err == nil || !strings.Contains(err.Error(), "cannot read GitHub's answer") {
		t.Errorf("an unreadable answer read %v", err)
	}
}

func prAnswer(t *testing.T, data string) *apiClient {
	t.Helper()
	return rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	})
}

func TestAPullRequestAnswerOfTheWrongShapeOrNoneIsRefused(t *testing.T) {
	_, err := prAnswer(t, `{"repository":"x"}`).fetchPR(pr{Repo: "a/b", Number: 1})
	mustFail(t, "wrong shape", err)
	if !strings.Contains(err.Error(), "cannot read GitHub's answer") {
		t.Errorf("a wrong shape was blamed on something else: %v", err)
	}
	_, err = prAnswer(t, `{"repository":{"pullRequest":null}}`).fetchPR(pr{Repo: "a/b", Number: 1})
	mustFail(t, "no pull request", err)
	if !strings.Contains(err.Error(), "no such pull request") {
		t.Errorf("the refusal blames the wrong thing: %v", err)
	}
}

// A commit with no rollup yet is an empty list, which assess never passes.
func TestAPullRequestWithNoRollupIsAnEmptyListNotAnError(t *testing.T) {
	for _, commits := range []string{`[]`, `[{"commit":{"statusCheckRollup":null}}]`} {
		c := prAnswer(t, `{"repository":{"pullRequest":{"headRefOid":"`+helperSHA+`","mergeable":"MERGEABLE","state":"OPEN","commits":{"nodes":`+commits+`}}}}`)
		p, err := c.fetchPR(pr{Repo: "a/b", Number: 1})
		if err != nil {
			t.Fatalf("%s: %v", commits, err)
		}
		if len(p.Rollup) != 0 || p.HeadRefOid != helperSHA {
			t.Errorf("%s: %+v", commits, p)
		}
		if v, _ := assess(p, 1); v == passed {
			t.Errorf("%s: an empty rollup passed", commits)
		}
	}
}

// pagedAnswers serves the given GraphQL data documents in order, one per call.
func pagedAnswers(t *testing.T, data ...string) *apiClient {
	t.Helper()
	n := 0
	return rawClient(t, func(w http.ResponseWriter, r *http.Request) {
		i := n
		if i >= len(data) {
			i = len(data) - 1
		}
		n++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":` + data[i] + `}`))
	})
}

func checksPage(next bool, cursor, commits string) string {
	if commits == "" {
		commits = `[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[],"pageInfo":{"hasNextPage":` + strconv.FormatBool(next) + `,"endCursor":"` + cursor + `"}}}}}]`
	}
	return `{"repository":{"pullRequest":{"headRefOid":"` + helperSHA + `","mergeable":"MERGEABLE","state":"OPEN","commits":{"nodes":` + commits + `}}}}`
}

// A partial list is never judged: no cursor, or a vanished later page, is an error.
func TestAPartialListOfChecksIsRefusedNotJudged(t *testing.T) {
	_, err := pagedAnswers(t, checksPage(true, "", "")).fetchPR(pr{Repo: "a/b", Number: 1})
	mustFail(t, "no cursor", err)
	if !strings.Contains(err.Error(), "no cursor") {
		t.Errorf("refused for another reason: %v", err)
	}
	for _, commits := range []string{`[]`, `[{"commit":{"statusCheckRollup":null}}]`} {
		_, err = pagedAnswers(t, checksPage(true, "c1", ""), checksPage(false, "", commits)).fetchPR(pr{Repo: "a/b", Number: 1})
		mustFail(t, "vanished page "+commits, err)
		if !strings.Contains(err.Error(), "vanished") {
			t.Errorf("%s: refused for another reason: %v", commits, err)
		}
	}
	// Two whole pages are fine.
	if _, err = pagedAnswers(t, checksPage(true, "c1", ""), checksPage(false, "", "")).fetchPR(pr{Repo: "a/b", Number: 1}); err != nil {
		t.Errorf("two whole pages: %v", err)
	}
}

func TestTooManyPagesOfChecksAreRefusedNotJudged(t *testing.T) {
	f := newFakeGitHub(t, "ok")
	for i := 0; i <= maxRollupPages; i++ {
		f.rollup = append(f.rollup, []string{greenCheck})
	}
	_, err := f.client().fetchPR(pr{Repo: "a/b", Number: 1})
	mustFail(t, "too many pages", err)
	if !strings.Contains(err.Error(), "more than") {
		t.Errorf("refused for another reason: %v", err)
	}
	// One page fewer is read in full.
	g := newFakeGitHub(t, "ok")
	for i := 0; i < maxRollupPages; i++ {
		g.rollup = append(g.rollup, []string{greenCheck})
	}
	p, err := g.client().fetchPR(pr{Repo: "a/b", Number: 1})
	if err != nil || len(p.Rollup) != maxRollupPages {
		t.Errorf("%d pages: %d checks, %v", maxRollupPages, len(p.Rollup), err)
	}
}

func TestABranchQueryGitHubRefusesIsAnError(t *testing.T) {
	f := newFakeGitHub(t, "fail")
	_, err := f.client().fetchBranch(pr{Repo: "a/b", Branch: "main"})
	mustFail(t, "branch", err)
	if !strings.Contains(err.Error(), "could not resolve") {
		t.Errorf("GitHub's words were lost: %v", err)
	}
}
