package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitsafe/gitsafe/ghauth"
	"github.com/go-gitsafe/gitsafe/ghbudget"
)

// ⛔⛔ THIS FILE EXISTS BECAUSE `gh` READS THE WRONG CREDENTIAL. It authenticates
// from GH_TOKEN or its own keyring and never from ~/.github-token, so a session
// could read a CI verdict — or a quota — with a token other than the one the
// rest of the fleet holds (user, 2026-11-28: `gh` is retired, reads included).
// prwait therefore speaks to the API itself, with the token file's token, which
// travels in the Authorization header and nowhere else: not in the URL, not in
// an argument, not in an environment variable, not in an error.
//
// API references, opened 2026-11-29:
//
//	docs.github.com/en/rest/pulls/pulls                  GET /repos/{o}/{r}/pulls/{n}
//	docs.github.com/en/rest/actions/workflow-runs        GET .../actions/runs, .../runs/{id}
//	docs.github.com/en/rest/rate-limit/rate-limit        GET /rate_limit
//	docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
//	docs.github.com/en/graphql/overview/rate-limits-and-node-limits-for-the-graphql-api
//
// A pull request's head, mergeability and check rollup are read with ONE
// GraphQL query, as `gh pr view` did, so a poll spends the same two budgets in
// the same proportion as before (REST for the runs, GraphQL for the rest) and
// the pacing computed from the number of targets stays right.

// defaultAPI is where the requests go unless -api-url says otherwise.
const defaultAPI = "https://api.github.com"

// maxBody bounds an answer: a runaway or hostile server must not fill memory.
const maxBody = 32 << 20

// requestTimeout bounds one request, so a stalled connection is a retried
// fetch error ("weather") and not a wait that hangs past its own timeout.
const requestTimeout = 60 * time.Second

// apiClient is the token-file client. The token is a field, never exported,
// never formatted: String is not defined on purpose, and every error that can
// quote a request goes through scrub.
type apiClient struct {
	base  string
	token string
	http  *http.Client
}

// newAPIClient reads the token file and builds the client.
//
// ⛔ A token is never sent over cleartext to a remote host: the base URL must be
// https, or http on a loopback address (what a test server is). Anything else
// is refused before the token is even read.
//
// ledger is where ghbudget records each response (who spent the shared quota);
// "" records nothing.
func newAPIClient(base, tokenFile, ledger string) (*apiClient, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("-api-url %q is not a plain http(s) URL", base)
	}
	if !secureBase(u) {
		return nil, fmt.Errorf("-api-url %q: the token is only sent over https (or http to a loopback address)", base)
	}
	tok, err := ghauth.Read(tokenFile)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{
		Timeout:   requestTimeout,
		Transport: ghbudget.Recorder(http.DefaultTransport, ledger),
		// A redirect may never carry the token to cleartext. net/http already
		// drops Authorization when the host changes.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if !secureBase(req.URL) {
				return errors.New("refused a redirect to a cleartext address")
			}
			return nil
		},
	}
	return &apiClient{base: strings.TrimRight(u.String(), "/"), token: tok, http: hc}, nil
}

// secureBase reports whether the token may be sent to u.
func secureBase(u *url.URL) bool {
	switch u.Scheme {
	case "https":
		// ⛔ The token file's token is GitHub's: it goes to GitHub, not to any
		// https host a flag names.
		return u.Hostname() == "api.github.com" || loopbackHost(u.Hostname())
	case "http":
		return loopbackHost(u.Hostname())
	}
	return false
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// scrub removes the token from a text that may quote a request.
func (c *apiClient) scrub(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, "<token>")
}

// repoPath renders OWNER/REPO for a URL path, each half escaped: a target comes
// from a command line and must not be able to add a query or another segment.
func repoPath(repo string) string {
	owner, name, _ := strings.Cut(repo, "/")
	return url.PathEscape(owner) + "/" + url.PathEscape(name)
}

// do sends one request and returns the answer's body and headers when the
// status is a success. Every other status is an error whose text carries
// GitHub's own sentence, which is the only evidence classifyQuota can use.
func (c *apiClient) do(method, path string, body []byte) ([]byte, http.Header, error) {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, nil, errors.New(c.scrub(err.Error()))
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "prwait")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, errors.New(c.scrub(err.Error()))
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, nil, errors.New(c.scrub(err.Error()))
	}
	if len(out) > maxBody {
		return nil, nil, fmt.Errorf("the answer is larger than %d bytes", maxBody)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, errors.New(c.scrub(refusal(resp.StatusCode, resp.Header, out)))
	}
	return out, resp.Header, nil
}

func (c *apiClient) get(path string) ([]byte, http.Header, error) {
	return c.do(http.MethodGet, path, nil)
}

// refusal words a non-success answer as "HTTP 403: <GitHub's sentence>".
//
// ⛔ A QUOTA MUST STILL READ AS ONE. classifyQuota works from the text, and
// GitHub does not always say "rate limit" in a refusal that is one: a 429, a
// Retry-After, or a 403 with x-ratelimit-remaining: 0 answers with whatever
// message its endpoint has. Those three are marked in words the classifier
// knows, so a quota is never retried as weather and never reported as red.
func refusal(status int, h http.Header, body []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &m)
	msg := strings.TrimSpace(m.Message)
	text := "HTTP " + strconv.Itoa(status)
	if msg != "" {
		text += ": " + msg
	}
	limited := status == http.StatusTooManyRequests ||
		(status == http.StatusForbidden && (h.Get("Retry-After") != "" || h.Get("X-RateLimit-Remaining") == "0"))
	if limited && !looksLikeQuota(text) {
		text += " (rate limit)"
	}
	return text
}

// gqlReply is the envelope of a GraphQL answer. A GraphQL error arrives with
// HTTP 200, so the status alone says nothing about it.
type gqlReply struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"errors"`
}

// graphql runs one query and returns its data. Any `errors` entry is an error,
// carrying GitHub's words (a rate limit says "API rate limit exceeded").
func (c *apiClient) graphql(query string, vars map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	out, _, err := c.do(http.MethodPost, "/graphql", body)
	if err != nil {
		return nil, err
	}
	var r gqlReply
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("cannot read GitHub's answer: %w", err)
	}
	if len(r.Errors) > 0 {
		msgs := make([]string, 0, len(r.Errors))
		for _, e := range r.Errors {
			m := strings.TrimSpace(e.Message)
			if e.Type == "RATE_LIMITED" && !looksLikeQuota(m) {
				m += " (rate limit)"
			}
			msgs = append(msgs, m)
		}
		return nil, errors.New(c.scrub(strings.Join(msgs, "; ")))
	}
	return r.Data, nil
}

// rollupPage is one page of a commit's check rollup.
type rollupPage struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []entry `json:"nodes"`
}

// fetchPR reads a pull request: head commit, mergeability, state, and EVERY
// page of the last commit's check rollup.
func (c *apiClient) fetchPR(t pr) (pr, error) {
	owner, name, _ := strings.Cut(t.Repo, "/")
	p := pr{Repo: t.Repo, Number: t.Number}
	var after any // null on the first page
	for page := 0; ; page++ {
		if page >= maxRollupPages {
			return pr{}, fmt.Errorf("github: %s: more than %d pages of checks; refusing to judge a partial list", t, maxRollupPages)
		}
		data, err := c.graphql(prQuery, map[string]any{"owner": owner, "name": name, "number": t.Number, "after": after})
		if err != nil {
			return pr{}, fmt.Errorf("github: %s: %v", t, err)
		}
		var d struct {
			Repository struct {
				PullRequest *struct {
					HeadRefOid string `json:"headRefOid"`
					Mergeable  string `json:"mergeable"`
					State      string `json:"state"`
					Commits    struct {
						Nodes []struct {
							Commit struct {
								StatusCheckRollup *struct {
									Contexts rollupPage `json:"contexts"`
								} `json:"statusCheckRollup"`
							} `json:"commit"`
						} `json:"nodes"`
					} `json:"commits"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			return pr{}, fmt.Errorf("%s: cannot read GitHub's answer: %w", t, err)
		}
		q := d.Repository.PullRequest
		if q == nil {
			return pr{}, fmt.Errorf("github: %s: no such pull request", t)
		}
		if page == 0 {
			p.HeadRefOid, p.Mergeable, p.State = q.HeadRefOid, q.Mergeable, q.State
		} else if q.HeadRefOid != p.HeadRefOid {
			// The head moved between two pages: the pages describe two commits.
			return pr{}, fmt.Errorf("github: %s: the head moved while its checks were being read (%s -> %s)", t, short(p.HeadRefOid), short(q.HeadRefOid))
		}
		if len(q.Commits.Nodes) == 0 || q.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
			if page > 0 {
				return pr{}, fmt.Errorf("github: %s: page %d of the checks vanished; refusing to judge a partial list", t, page+1)
			}
			return p, nil // no rollup yet: an empty list, which assess never passes
		}
		ctx := q.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts
		p.Rollup = append(p.Rollup, ctx.Nodes...)
		if !ctx.PageInfo.HasNextPage {
			return p, nil
		}
		if ctx.PageInfo.EndCursor == "" {
			return pr{}, fmt.Errorf("github: %s: more checks follow but GitHub gave no cursor; refusing to judge a partial list", t)
		}
		after = ctx.PageInfo.EndCursor
	}
}

// branchQueryData is the shape branchQuery answers.
type branchQueryData struct {
	Repository struct {
		Ref *struct {
			Target struct {
				Oid               string `json:"oid"`
				StatusCheckRollup *struct {
					Contexts struct {
						Nodes []entry `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
				AssociatedPullRequests struct {
					Nodes []assocPR `json:"nodes"`
				} `json:"associatedPullRequests"`
			} `json:"target"`
		} `json:"ref"`
	} `json:"repository"`
}

// fetchBranch reads a branch's head commit and check rollup, and which open
// pull request (if any) has it as its head.
func (c *apiClient) fetchBranch(t pr) (pr, error) {
	owner, name, _ := strings.Cut(t.Repo, "/")
	data, err := c.graphql(branchQuery, map[string]any{"owner": owner, "name": name, "ref": "refs/heads/" + t.Branch})
	if err != nil {
		return pr{}, fmt.Errorf("github: %s: %v", t, err)
	}
	return decodeBranch(data, t)
}

// decodeBranch turns branchQuery's data into the observation every rule here
// understands.
//
// ⛔⛔ "MERGEABLE" IS THE BARE-BRANCH DEFAULT, supplied here because a branch is
// neither open nor merged and has nothing to merge into — and it is a LIE when
// the branch is the head of an open pull request, which is why
// branchMergeable refines it from the associated pull requests.
func decodeBranch(data []byte, t pr) (pr, error) {
	var d branchQueryData
	if err := json.Unmarshal(data, &d); err != nil {
		return pr{}, fmt.Errorf("%s: cannot read GitHub's answer: %w", t, err)
	}
	p := pr{Repo: t.Repo, Number: t.Number, Branch: t.Branch, Run: t.Run, State: "OPEN"}
	if ref := d.Repository.Ref; ref != nil {
		p.HeadRefOid = ref.Target.Oid
		p.Assoc = ref.Target.AssociatedPullRequests.Nodes
		if ref.Target.StatusCheckRollup != nil {
			p.Rollup = ref.Target.StatusCheckRollup.Contexts.Nodes
		}
	}
	p.Mergeable, p.AssocPR = branchMergeable(p.Branch, p.Assoc)
	return p, nil
}

// fetchRun reads one workflow run as the single check it is.
func (c *apiClient) fetchRun(t pr) (pr, error) {
	out, _, err := c.get(fmt.Sprintf("/repos/%s/actions/runs/%d", repoPath(t.Repo), t.Run))
	if err != nil {
		return pr{}, fmt.Errorf("github: %s: %v", t, err)
	}
	return decodeRun(out, t)
}

// decodeRun reshapes a REST workflow run into the object every rule here
// already understands: one CheckRun whose name is the workflow's.
//
// ⛔ UPPERCASED, because Entry.Done tests `COMPLETED` — the GraphQL spelling —
// while the REST API answers `completed`. Left lowercase the run would never
// look done and prwait would wait out its timeout on a finished, green build:
// the failure this target exists to prevent, wearing the opposite sign. A run
// still going has a NULL conclusion, which decodes to "" and stays "".
//
// head_sha is carried too, so a run's verdict can name the commit it is about
// like every other target's.
func decodeRun(out []byte, t pr) (pr, error) {
	var r struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HeadSHA    string `json:"head_sha"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return pr{}, fmt.Errorf("%s: cannot read GitHub's answer: %w", t, err)
	}
	return pr{
		Repo: t.Repo, Run: t.Run,
		Mergeable: "MERGEABLE", State: "OPEN",
		HeadRefOid: r.HeadSHA,
		Rollup: []entry{{
			Typename:   "CheckRun",
			Name:       r.Name + " (run)",
			Status:     strings.ToUpper(r.Status),
			Conclusion: strings.ToUpper(r.Conclusion),
		}},
	}, nil
}

// budget returns the reader of GET /rate_limit, through the same client.
//
// ⚠ IT IS FREE OF THE PRIMARY LIMIT ONLY. GitHub's own words, read
// 2026-11-21: "Calling this endpoint does not count against your primary rate
// limit, but it can count against your secondary rate limit." So it is read
// once before the wait starts and once per refusal, never per poll.
//
// ⛔ A resource ghbudget could not read completely is an ERROR here, never a
// zero: a budget "0 of 0" would have preflight refuse a wait that would work.
func (c *apiClient) budget() budgetReader {
	return func() (budget, error) {
		ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
		defer cancel()
		rs, err := ghbudget.ReadRateLimit(ctx, c.http, c.base, c.token)
		if err != nil {
			return budget{}, errors.New(c.scrub(err.Error()))
		}
		var b budget
		var haveCore, haveGraphQL bool
		for _, r := range rs {
			res := resource{Limit: r.Limit, Remaining: r.Remaining, Reset: r.Reset}
			switch r.Resource {
			case "core":
				b.Core, haveCore = res, true
			case "graphql":
				b.GraphQL, haveGraphQL = res, true
			}
		}
		if !haveCore || !haveGraphQL {
			return budget{}, errors.New("rate_limit: the answer does not report both the core and the graphql budget")
		}
		return b, nil
	}
}
