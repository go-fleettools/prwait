package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// jobsFixture builds the jobs answer for run 50029483808 with one job (id 777)
// whose signature fields are the arguments.
func jobsFixture(conclusion, runnerName string, runnerID int, steps string) string {
	return `{"jobs":[{"id":777,"name":"test (macos-latest)","conclusion":"` + conclusion +
		`","runner_id":` + itoa(runnerID) + `,"runner_name":"` + runnerName +
		`","labels":["macos-latest"],"steps":` + steps + `}]}`
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	return "9" // any non-zero id
}

const (
	annNotAcquired = `[{"annotation_level":"failure","message":"The job was not acquired by Runner of type hosted even after multiple attempts"},{"annotation_level":"notice","message":"Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."}]`
	annOther       = `[{"annotation_level":"notice","message":"Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."}]`
	annNotice      = `[{"annotation_level":"notice","message":"The job was not acquired by Runner of type hosted even after multiple attempts"}]`
)

type notAcqAPI struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []string
}

func newNotAcqAPI(t *testing.T, jobs, ann string) *notAcqAPI {
	t.Helper()
	a := &notAcqAPI{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.hits = append(a.hits, r.URL.Path)
		a.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			_, _ = w.Write([]byte(jobs))
		case strings.HasSuffix(r.URL.Path, "/annotations"):
			_, _ = w.Write([]byte(ann))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *notAcqAPI) requests() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.hits)
}

func (a *notAcqAPI) annotationReads() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, h := range a.hits {
		if strings.HasSuffix(h, "/annotations") {
			n++
		}
	}
	return n
}

func (a *notAcqAPI) client(t *testing.T) *apiClient {
	t.Helper()
	c, err := newAPIClient(a.srv.URL, tokenFile(t), "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var head40 = strings.Repeat("a", 40)

// macosPR is a pull request whose macOS lane (check run 777) ended CANCELLED
// beside a green ubuntu lane, with one workflow run of the given conclusion.
func macosPR(runConclusion string) pr {
	return pr{
		Repo: "go-gitsafe/gitsafe", Number: 1, Mergeable: "MERGEABLE", HeadRefOid: head40,
		Rollup: []entry{
			{Typename: "CheckRun", Name: "test (ubuntu-latest)", Status: "COMPLETED", Conclusion: "SUCCESS", DatabaseID: 776},
			{Typename: "CheckRun", Name: "test (macos-latest)", Status: "COMPLETED", Conclusion: "CANCELLED", DatabaseID: 777},
		},
		Runs: []wfrun{{ID: 50029483808, Name: "ci", Status: "completed", Conclusion: runConclusion, Event: "push"}},
	}
}

// waitOn runs the real wait loop, with the real classifier, over a red macOS
// lane, and returns the report and the overall result.
func waitOn(t *testing.T, a *notAcqAPI, runConclusion string) (string, bool) {
	t.Helper()
	var out bytes.Buffer
	w := waiterOver(t, func(pr) (pr, error) { return macosPR(runConclusion), nil }, &out)
	w.classify = apiClassifier(a.client(t))
	ok := w.wait([]pr{{Repo: "go-gitsafe/gitsafe", Number: 1}})
	return out.String(), ok
}

func TestNotAcquiredIsNamedAndStaysRed(t *testing.T) {
	a := newNotAcqAPI(t, jobsFixture("cancelled", "", 0, "[]"), annNotAcquired)
	got, ok := waitOn(t, a, "cancelled")
	if ok {
		t.Fatalf("a NOT-ACQUIRED job was reported as a pass:\n%s", got)
	}
	for _, want := range []string{"FAIL", "test (macos-latest)=NOT-ACQUIRED", "GitHub never gave it a runner"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "test (macos-latest)=CANCELLED") {
		t.Errorf("the job still reads as a plain CANCELLED:\n%s", got)
	}
}

// Each missing part of the signature gives the old CANCELLED.
func TestEachMissingPartOfTheSignatureStaysCancelled(t *testing.T) {
	cases := []struct {
		name, jobs, ann string
		annReads        int
	}{
		{"no annotation", jobsFixture("cancelled", "", 0, "[]"), annOther, 1},
		{"annotation is only a notice", jobsFixture("cancelled", "", 0, "[]"), annNotice, 1},
		{"has steps", jobsFixture("cancelled", "", 0, `[{"name":"Set up job"}]`), annNotAcquired, 0},
		{"has runner id", jobsFixture("cancelled", "", 1, "[]"), annNotAcquired, 0},
		{"has runner name", jobsFixture("cancelled", "GitHub Actions 4", 0, "[]"), annNotAcquired, 0},
		{"failure not cancelled", jobsFixture("failure", "", 0, "[]"), annNotAcquired, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newNotAcqAPI(t, tc.jobs, tc.ann)
			got, ok := waitOn(t, a, "cancelled")
			if ok {
				t.Fatalf("a red lane passed:\n%s", got)
			}
			if !strings.Contains(got, "test (macos-latest)=CANCELLED") || strings.Contains(got, "NOT-ACQUIRED") {
				t.Errorf("want the old CANCELLED, got:\n%s", got)
			}
			// The bound: annotations are read only for a job whose shape matched.
			if n := a.annotationReads(); n != tc.annReads {
				t.Errorf("%d annotation reads, want %d", n, tc.annReads)
			}
		})
	}
}

// ⛔ M1: a check with the same NAME but another id (another workflow, cancelled
// by concurrency) must keep the name CANCELLED.
func TestASameNamedCheckOfAnotherWorkflowStaysCancelled(t *testing.T) {
	a := newNotAcqAPI(t, jobsFixture("cancelled", "", 0, "[]"), annNotAcquired)
	p := pr{
		Repo: "o/r", Number: 1, Mergeable: "MERGEABLE", HeadRefOid: head40,
		Rollup: []entry{
			{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "CANCELLED", DatabaseID: 777},
			{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "CANCELLED", DatabaseID: 888},
			{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "CANCELLED"}, // id unread
		},
		Runs: []wfrun{{ID: 50029483808, Name: "ci", Status: "completed", Conclusion: "cancelled", Event: "push"}},
	}
	// The job 777 is called "test (macos-latest)" in the fixture; the rollup
	// calls it "test": the id, not the name, is what binds them.
	if err := markNotAcquired(a.client(t), &p); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range p.Rollup {
		got = append(got, e.Conclusion)
	}
	if want := "NOT-ACQUIRED,CANCELLED,CANCELLED"; strings.Join(got, ",") != want {
		t.Fatalf("conclusions %v, want %s", got, want)
	}
}

// ⛔ M2: nothing is read while the wait is still going; the reads happen once,
// after the verdict.
func TestTheReadsWaitForTheVerdictAndRunOnce(t *testing.T) {
	a := newNotAcqAPI(t, jobsFixture("cancelled", "", 0, "[]"), annNotAcquired)
	polls := 0
	fetch := func(pr) (pr, error) {
		polls++
		p := macosPR("cancelled")
		if polls < 6 {
			// another lane is still running: not a verdict yet
			p.Rollup = append(p.Rollup, entry{Typename: "CheckRun", Name: "slow", Status: "IN_PROGRESS", DatabaseID: 900})
			if n := a.requests(); n != 0 {
				t.Errorf("poll %d: %d requests were spent before any verdict", polls, n)
			}
		}
		return p, nil
	}
	var out bytes.Buffer
	w := waiterOver(t, fetch, &out)
	w.classify = apiClassifier(a.client(t))
	if w.wait([]pr{{Repo: "o/r", Number: 1}}) {
		t.Fatalf("red lane passed:\n%s", out.String())
	}
	if polls != 6 {
		t.Fatalf("%d polls, want 6", polls)
	}
	// one jobs read + one annotation read, for the single verdict
	if n := a.requests(); n != 2 {
		t.Errorf("%d requests after the verdict, want 2: %v", n, a.hits)
	}
	if !strings.Contains(out.String(), "NOT-ACQUIRED") {
		t.Errorf("not named:\n%s", out.String())
	}
}

// A run that is not cancelled costs no extra request at all: not a failed one,
// not a green one.
func TestARunThatIsNotCancelledCostsNoExtraRequest(t *testing.T) {
	a := newNotAcqAPI(t, jobsFixture("cancelled", "", 0, "[]"), annNotAcquired)
	_, _ = waitOn(t, a, "failure")
	if n := a.requests(); n != 0 {
		t.Errorf("extra requests for a failed run: %v", a.hits)
	}

	green := pr{
		Repo: "o/r", Number: 1, Mergeable: "MERGEABLE", HeadRefOid: head40,
		Rollup: []entry{{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS", DatabaseID: 1}},
		Runs:   []wfrun{{ID: 1, Name: "ci", Status: "completed", Conclusion: "success", Event: "push", WorkflowID: 1, Number: 1}},
	}
	var out bytes.Buffer
	w := waiterOver(t, func(pr) (pr, error) { return green, nil }, &out)
	w.classify = apiClassifier(a.client(t))
	if !w.wait([]pr{{Repo: "o/r", Number: 1}}) {
		t.Fatalf("a green target did not pass:\n%s", out.String())
	}
	if n := a.requests(); n != 0 {
		t.Errorf("extra requests for a green run: %v", a.hits)
	}
}

// errServer answers each of the four endpoints with a status and a body.
func errServer(t *testing.T, jobsCode int, jobs string, annCode int, ann string) *notAcqAPI {
	t.Helper()
	a := &notAcqAPI{}
	runs := `{"workflow_runs":[{"id":50029483808,"name":"ci","status":"completed","conclusion":"cancelled","event":"push","workflow_id":1,"run_number":1}]}`
	gql := `{"data":{"repository":{"pullRequest":{"headRefOid":"` + head40 + `","mergeable":"MERGEABLE","state":"OPEN","commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"__typename":"CheckRun","name":"test (macos-latest)","status":"COMPLETED","conclusion":"CANCELLED","databaseId":777}]}}}}]}}}}}`
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/graphql"):
			_, _ = w.Write([]byte(gql))
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			_, _ = w.Write([]byte(runs))
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			w.WriteHeader(jobsCode)
			_, _ = w.Write([]byte(jobs))
		case strings.HasSuffix(r.URL.Path, "/annotations"):
			w.WriteHeader(annCode)
			_, _ = w.Write([]byte(ann))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}

// A read that fails is an ERROR, never a quiet fall back to CANCELLED.
func TestUnreadableJobsOrAnnotationsAreErrors(t *testing.T) {
	good := jobsFixture("cancelled", "", 0, "[]")
	cases := []struct {
		name     string
		jc       int
		jobs     string
		ac       int
		ann, msg string
	}{
		{"jobs refused", 500, `{"message":"boom"}`, 200, annNotAcquired, "HTTP 500"},
		{"jobs not json", 200, `<html>`, 200, annNotAcquired, "cannot read the jobs"},
		{"annotations refused", 200, good, 500, `{"message":"boom"}`, "HTTP 500"},
		{"annotations not json", 200, good, 200, `<html>`, "cannot read the annotations"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := errServer(t, tc.jc, tc.jobs, tc.ac, tc.ann)
			p := macosPR("cancelled")
			err := markNotAcquired(a.client(t), &p)
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("got error %v, want one containing %q", err, tc.msg)
			}
			if p.Rollup[1].Conclusion != "CANCELLED" {
				t.Errorf("an unread cause renamed the job: %s", p.Rollup[1].Conclusion)
			}
		})
	}
}

// ⛔ L3: an unreadable cause is reported UNREAD; the red target stays red, is
// NOT a quota stop (exit 1, not 3), and the other targets are still judged.
func TestAnUnreadCauseStaysRedAndDoesNotStopTheOtherLanes(t *testing.T) {
	green := pr{
		Repo: "o/r", Number: 2, Mergeable: "MERGEABLE", HeadRefOid: head40,
		Rollup: []entry{{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS", DatabaseID: 1}},
	}
	fetch := func(t pr) (pr, error) {
		if t.Number == 2 {
			return green, nil
		}
		return macosPR("cancelled"), nil
	}
	var out bytes.Buffer
	w := waiterOver(t, fetch, &out)
	w.classify = func(*pr) error { return errors.New("github: HTTP 403: API rate limit exceeded") }
	got := w.run([]pr{{Repo: "go-gitsafe/gitsafe", Number: 1}, {Repo: "o/r", Number: 2}})
	if got != someRed || got.status() != 1 {
		t.Fatalf("outcome %v (status %d), want someRed and exit 1:\n%s", got, got.status(), out.String())
	}
	report := out.String()
	for _, want := range []string{"NOT-ACQUIRED UNREAD", "test (macos-latest)=CANCELLED", "FAIL", "o/r#2", "PASS"} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}
}

// End to end through the real fetcher and classifier: the verdict names
// NOT-ACQUIRED.
func TestTheFetcherAndClassifierReportNotAcquired(t *testing.T) {
	a := errServer(t, 200, jobsFixture("cancelled", "", 0, "[]"), 200, annNotAcquired)
	c := a.client(t)
	var out bytes.Buffer
	w := waiterOver(t, apiFetcher(c), &out)
	w.classify = apiClassifier(c)
	if w.wait([]pr{{Repo: "o/r", Number: 1}}) {
		t.Fatalf("a never-acquired job passed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "test (macos-latest)=NOT-ACQUIRED") {
		t.Fatalf("not named:\n%s", out.String())
	}
}
