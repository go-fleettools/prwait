package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// jobsFixture builds the jobs answer for run 50029483808 with one job whose
// signature fields are the arguments.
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

// waitOn runs the real wait loop with a fetcher that applies markNotAcquired to
// a red macOS lane, and returns the report and the overall result.
func waitOn(t *testing.T, a *notAcqAPI, runConclusion string) (string, bool) {
	t.Helper()
	c, err := newAPIClient(a.srv.URL, tokenFile(t), "")
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(pr) (pr, error) {
		p := pr{
			Repo: "go-gitsafe/gitsafe", Number: 1, Mergeable: "MERGEABLE",
			HeadRefOid: strings.Repeat("a", 40),
			Rollup: []entry{
				{Typename: "CheckRun", Name: "test (ubuntu-latest)", Status: "COMPLETED", Conclusion: "SUCCESS"},
				{Typename: "CheckRun", Name: "test (macos-latest)", Status: "COMPLETED", Conclusion: "CANCELLED"},
			},
			Runs: []wfrun{{ID: 50029483808, Name: "ci", Status: "completed", Conclusion: runConclusion, Event: "push"}},
		}
		return p, markNotAcquired(c, &p)
	}
	var out bytes.Buffer
	ok := waiterOver(t, fetch, &out).wait([]pr{{Repo: "go-gitsafe/gitsafe", Number: 1}})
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

// A run that is not cancelled costs no extra request at all.
func TestAGreenOrFailedRunCostsNoExtraRequest(t *testing.T) {
	a := newNotAcqAPI(t, jobsFixture("cancelled", "", 0, "[]"), annNotAcquired)
	_, _ = waitOn(t, a, "failure")
	if len(a.hits) != 0 {
		t.Errorf("extra requests for a non-cancelled run: %v", a.hits)
	}
}
