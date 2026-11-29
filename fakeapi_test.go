package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub is a stand-in for api.github.com: an httptest server that answers
// the four things prwait asks (the GraphQL query, a workflow run, the runs of a
// commit, /rate_limit) by mode, and records every request it received.
//
// It replaces the fake `gh` binary this package used to re-run itself as: prwait
// no longer runs any program, so the seam is the network, and the network is
// where the credential can be checked (TestTheTokenTravelsInTheAuthorizationHeaderOnly).
type fakeGitHub struct {
	t    *testing.T
	srv  *httptest.Server
	mode string

	mu    sync.Mutex
	calls []string // "METHOD request-URI", in order
	// badAuth lists the requests that did not carry exactly the test token as a
	// bearer; tokenInURL those whose URL or body held the token.
	badAuth    []string
	tokenInURL []string

	// moveHead makes pages after the first answer another head commit.
	moveHead bool
	// lastVars are the variables of the latest GraphQL request.
	lastVars map[string]any
	// rollup overrides the check nodes (JSON objects) of a pull request, one
	// slice per page; empty means "by mode".
	rollup [][]string
	// assoc is the JSON array answered as a branch's associatedPullRequests.
	assoc string
	// head is the commit answered; helperSHA by default.
	head string
	// mergeable is the pull request's mergeability; MERGEABLE by default.
	mergeable string
	// runs is the JSON array answered as workflow_runs; empty by default.
	runs string
	// runStatus and runConclusion are the single run's, for a `!id` target.
	runStatus, runConclusion string
}

// testToken is what the token file holds in every test. It is distinctive so
// that finding it anywhere but in the Authorization header is unmistakable.
const testToken = "ghp_PRWAITtestTOKENdoNOTleak0123456789"

// helperSHA is the head commit the fake reports, so the runs query has
// something to be bound to.
const helperSHA = "769bfee014e24a9070938cbea578565b1dc68add"

func newFakeGitHub(t *testing.T, mode string) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, mode: mode, head: helperSHA, mergeable: "MERGEABLE", runStatus: "completed", runConclusion: "success"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// tokenFile writes the token file the client reads.
func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// client is the token-file client pointed at this server, with no ledger.
func (f *fakeGitHub) client() *apiClient {
	f.t.Helper()
	c, err := newAPIClient(f.srv.URL, tokenFile(f.t), "")
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// flags are the command-line flags that point a child prwait at this server.
func (f *fakeGitHub) flags(t *testing.T) []string {
	t.Helper()
	return []string{"-api-url", f.srv.URL, "-token-file", tokenFile(t)}
}

// requests returns the requests received so far.
func (f *fakeGitHub) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeGitHub) write(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		f.badAuth = append(f.badAuth, r.Method+" "+r.URL.RequestURI())
	}
	if strings.Contains(r.URL.String(), testToken) || strings.Contains(string(body), testToken) {
		f.tokenInURL = append(f.tokenInURL, r.Method+" "+r.URL.RequestURI())
	}
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		f.write(w, 401, `{"message":"Bad credentials"}`)
		return
	}
	switch p := r.URL.Path; {
	case p == "/rate_limit":
		f.rateLimit(w)
	case p == "/graphql":
		f.graphql(w, body)
	case strings.HasSuffix(p, "/actions/runs"):
		switch f.mode {
		case "runsfail":
			f.write(w, 500, `{"message":"boom: runs endpoint down"}`)
		case "runssilent":
			f.write(w, 500, ``)
		case "badruns":
			f.write(w, 200, "}{ not json")
		default:
			runs := f.runs
			if runs == "" {
				runs = "[]"
			}
			f.write(w, 200, `{"workflow_runs":`+runs+`}`)
		}
	case strings.Contains(p, "/actions/runs/"):
		switch f.mode {
		case "silentfail":
			f.write(w, 500, ``)
		case "badrun":
			f.write(w, 200, "}{ not json")
		default:
			concl := "null"
			if f.runConclusion != "" {
				concl = `"` + f.runConclusion + `"`
			}
			f.write(w, 200, `{"name":"build","status":"`+f.runStatus+`","conclusion":`+concl+`,"head_sha":"`+f.head+`"}`)
		}
	default:
		f.write(w, 404, `{"message":"Not Found"}`)
	}
}

func (f *fakeGitHub) rateLimit(w http.ResponseWriter) {
	switch f.mode {
	case "silentfail":
		f.write(w, 500, ``)
	case "spent":
		f.write(w, 200, `{"resources":{`+
			`"core":{"limit":5000,"remaining":0,"reset":1795289130,"used":5000},`+
			`"graphql":{"limit":5000,"remaining":0,"reset":1795289200,"used":5000}}}`)
	case "quotafail":
		f.write(w, 403, `{"message":"API rate limit exceeded for user ID 11405852."}`)
	case "norate":
		f.write(w, 200, `{"resources":{"core":{"limit":5000,"remaining":10,"reset":1795289130}}}`)
	default:
		f.write(w, 200, `{"resources":{`+
			`"core":{"limit":5000,"remaining":3748,"reset":1795289130,"used":1252},`+
			`"graphql":{"limit":5000,"remaining":4900,"reset":1795289200,"used":100}}}`)
	}
}

const (
	greenCheck = `{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"SUCCESS"}`
	redCheck   = `{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"FAILURE"}`
)

func (f *fakeGitHub) graphql(w http.ResponseWriter, body []byte) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		f.write(w, 400, `{"message":"Problems parsing JSON"}`)
		return
	}
	f.mu.Lock()
	f.lastVars = req.Variables
	f.mu.Unlock()
	switch f.mode {
	case "badpr":
		f.write(w, 200, "}{ not json")
		return
	case "silentfail":
		f.write(w, 500, ``)
		return
	case "quota":
		f.write(w, 200, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit already exceeded for user ID 11405852."}]}`)
		return
	case "rl429":
		w.Header().Set("Retry-After", "60")
		f.write(w, 429, `{"message":"Slow down."}`)
		return
	case "rl403":
		w.Header().Set("X-RateLimit-Remaining", "0")
		f.write(w, 403, `{"message":"Forbidden"}`)
		return
	case "notfound":
		f.write(w, 200, `{"data":{"repository":{"pullRequest":null}},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a PullRequest with the number of 1."}]}`)
		return
	case "fail":
		f.write(w, 200, `{"errors":[{"type":"NOT_FOUND","message":"could not resolve to a PullRequest"}]}`)
		return
	}
	head := f.head
	if f.mode == "nosha" {
		head = ""
	}
	if _, isBranch := req.Variables["ref"]; isBranch {
		nodes := f.nodes(0)
		assoc := f.assoc
		if assoc == "" {
			assoc = "[]"
		}
		f.write(w, 200, `{"data":{"repository":{"ref":{"target":{"oid":"`+head+`",`+
			`"statusCheckRollup":{"contexts":{"nodes":`+nodes+`}},`+
			`"associatedPullRequests":{"nodes":`+assoc+`}}}}}}`)
		return
	}
	page := 0
	if a, ok := req.Variables["after"].(string); ok {
		for i := range f.rollup {
			if a == "cursor-"+string(rune('0'+i)) {
				page = i + 1
			}
		}
	}
	if f.moveHead && page > 0 {
		head = "0123456789abcdef0123456789abcdef01234567"
	}
	hasNext, cursor := "false", ""
	if page+1 < len(f.rollup) {
		hasNext, cursor = "true", "cursor-"+string(rune('0'+page))
	}
	f.write(w, 200, `{"data":{"repository":{"pullRequest":{"headRefOid":"`+head+`","mergeable":"`+f.mergeable+`","state":"OPEN",`+
		`"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{`+
		`"pageInfo":{"hasNextPage":`+hasNext+`,"endCursor":"`+cursor+`"},"nodes":`+f.nodes(page)+`}}}}]}}}}}`)
}

// nodes renders the check nodes of one page, by override or by mode.
func (f *fakeGitHub) nodes(page int) string {
	if len(f.rollup) > 0 {
		return "[" + strings.Join(f.rollup[page], ",") + "]"
	}
	switch f.mode {
	case "green", "nosha", "badruns", "runsfail", "runssilent":
		return "[" + greenCheck + "]"
	case "red":
		return "[" + redCheck + "]"
	}
	return "[]"
}
