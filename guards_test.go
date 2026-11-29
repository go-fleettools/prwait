package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// ⛔ NO init() HERE, AND NO -failfast. An earlier version of this file turned
// -failfast on for the whole package, so that a broken entry.done() would end
// the run at the first red test instead of letting the next one spin on an
// hour-long timeout. It worked, and it was the wrong place: -failfast set from
// a committed test file applies to every run of this package, in CI included,
// where it means the first failure hides all the others — and it was
// load-bearing on go sorting test files by name, so adding a file called
// g*_test.go would have silently removed the protection. The hang was in
// testWaiter's own timeout (main_test.go), and that is where it is bounded.

// A StatusContext carries no name, only a context, and a report that called it
// "(unnamed)" would send the reader hunting for a lane they cannot identify.
func TestAStatusContextIsNamedByItsContext(t *testing.T) {
	if got := (entry{Context: "ci/third-party"}).Label(); got != "ci/third-party" {
		t.Errorf("label = %q, want the context", got)
	}
	if got := (entry{Name: "test", Context: "ci/other"}).Label(); got != "test" {
		t.Errorf("label = %q, a name must outrank a context", got)
	}
	if got := (entry{}).Label(); got != "(unnamed)" {
		t.Errorf("label = %q, want (unnamed)", got)
	}
}

// done() must read a CheckRun by its status and never fall through to state:
// a COMPLETED check run has no state, so judging it by state calls it
// pending forever. Asserted on the entry AND through a wait whose clock is
// fake and whose timeout is three minutes, so a regression ends as a wrong
// verdict in milliseconds and never as a hang.
func TestACompletedCheckRunIsFinishedWhateverItsStateSays(t *testing.T) {
	cases := []struct {
		e    entry
		want bool
	}{
		{entry{Status: "COMPLETED"}, true},
		{entry{Status: "IN_PROGRESS"}, false},
		{entry{Status: "QUEUED", State: "SUCCESS"}, false},
		{entry{Status: "COMPLETED", State: "PENDING"}, true},
		{entry{State: "SUCCESS"}, true},
		{entry{State: "PENDING"}, false},
	}
	for _, c := range cases {
		if got := c.e.Done(); got != c.want {
			t.Errorf("%+v: done() = %v, want %v", c.e, got, c.want)
		}
	}

	clock := time.Unix(0, 0)
	w := testWaiter(t, func(pr) (pr, error) {
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}}}, nil
	})
	w.now = boundedNow(t, &clock)
	w.sleep = boundedSleep(t, &clock, 0)
	w.interval = time.Minute
	w.timeout = 3 * time.Minute
	out := &strings.Builder{}
	w.out = out
	if !w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatalf("a finished, green check run did not pass: %q", out)
	}
	if !strings.Contains(out.String(), "a/b#1 PASS") || strings.Contains(out.String(), "TIMEOUT") {
		t.Errorf("output = %q", out)
	}
}

// Workflow runs come back in an order a report can rely on: by name, then by
// event. The events here run OPPOSITE to the names, so an order that falls
// through to the event for two different names is exposed on every run, not
// only on an unlucky map iteration.
func TestLatestRunsAreOrderedByNameThenByEvent(t *testing.T) {
	in := []wfrun{
		{Name: "pages", WorkflowID: 3, Event: "a", Number: 1},
		{Name: "build", WorkflowID: 2, Event: "z", Number: 1},
		{Name: "lint", WorkflowID: 1, Event: "m", Number: 1},
		{Name: "build", WorkflowID: 2, Event: "b", Number: 1},
	}
	var got []string
	for _, r := range latestRuns(in) {
		got = append(got, r.Name+"/"+r.Event)
	}
	want := []string{"build/b", "build/z", "lint/m", "pages/a"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// A target with no repository anywhere is refused FOR THAT REASON. Another
// check happens to refuse an empty repository too ("is not OWNER/REPO"), so
// asserting only that an error came back would pass without the guard.
func TestATargetWithNoRepositoryIsRefusedAsHavingNone(t *testing.T) {
	for _, arg := range []string{"123", "!123", "@main"} {
		_, err := parseTarget(arg, "")
		if err == nil {
			t.Errorf("%q with no -repo was accepted", arg)
			continue
		}
		if !strings.Contains(err.Error(), "no repository") {
			t.Errorf("%q: the refusal does not say there is no repository: %v", arg, err)
		}
	}
}

// trim is asserted on BOTH sides of its boundary, and on the boundary itself,
// by value: a missing guard must go red as a wrong answer, not as a crash.
func TestTrimKeepsEverythingUpToTheLimitAndMarksTheRest(t *testing.T) {
	a, b, c := []string{"a"}, []string{"a", "b"}, []string{"a", "b", "c"}
	if got := trim(b, 2); !reflect.DeepEqual(got, b) {
		t.Errorf("trim at the limit = %q, want %q", got, b)
	}
	if got := trim(nil, 0); len(got) != 0 {
		t.Errorf("trim of nothing = %q, want nothing", got)
	}
	if got, want := trim(c, 2), []string{"a", "b", "…"}; !reflect.DeepEqual(got, want) {
		t.Errorf("trim over the limit = %q, want %q", got, want)
	}
	if got, want := trim(c, 0), []string{"…"}; !reflect.DeepEqual(got, want) {
		t.Errorf("trim to zero = %q, want %q", got, want)
	}
	// Under the limit: a recovered panic is reported as an assertion.
	func() {
		defer func() {
			if recover() != nil {
				t.Errorf("trim under the limit could not return its input")
			}
		}()
		if got := trim(a, 2); !reflect.DeepEqual(got, a) {
			t.Errorf("trim under the limit = %q, want %q", got, a)
		}
	}()
	// The input is never modified by the marker.
	if !reflect.DeepEqual(c, []string{"a", "b", "c"}) {
		t.Errorf("trim wrote into its input: %q", c)
	}
}

// An answer GitHub gives that is not JSON is refused as unreadable; without the
// refusal the empty answer is reported as a missing head commit, which blames
// the wrong thing.
func TestAnUnreadablePullRequestAnswerIsRefusedAsUnreadable(t *testing.T) {
	f := newFakeGitHub(t, "badpr")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err == nil {
		t.Fatal("an unreadable answer was accepted")
	}
	if !strings.Contains(err.Error(), "cannot read GitHub's answer") {
		t.Errorf("the refusal blames the wrong thing: %v", err)
	}
	if calls := f.requests(); len(calls) != 1 {
		t.Errorf("GitHub was asked %d times, want 1 (no runs query for an unreadable answer): %q", len(calls), calls)
	}
}

// A runs query that FAILS is an error carrying GitHub's message, never an
// absence of runs. Without the check the empty output fails to parse and the
// error names the wrong cause and loses GitHub's message.
func TestAFailingRunsQueryIsAnErrorCarryingGitHubsMessage(t *testing.T) {
	f := newFakeGitHub(t, "runsfail")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err == nil {
		t.Fatal("a failing runs query was accepted")
	}
	for _, want := range []string{"workflow runs for " + short(helperSHA), "boom: runs endpoint down", "HTTP 500"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing from %v", want, err)
		}
	}
}

// ⛔ A RUN TARGET IS NEVER ASKED FOR ITS COMMIT'S OTHER RUNS. Asserted on what
// GitHub was ASKED, not on what came back: the answer is the same either way
// once the runs list is empty, and the defect is the extra call.
func TestARunTargetNeverReadsTheRunsOfItsCommit(t *testing.T) {
	f := newFakeGitHub(t, "ok")
	p, err := apiFetcher(f.client())(pr{Repo: "a/b", Run: 123})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	calls := f.requests()
	if len(calls) != 1 {
		t.Fatalf("GitHub was asked %d times for a run, want exactly 1: %q", len(calls), calls)
	}
	if calls[0] != "GET /repos/a/b/actions/runs/123" {
		t.Errorf("the one call was %q", calls[0])
	}
	if p.Runs != nil {
		t.Errorf("a run target carries workflow runs: %+v", p.Runs)
	}

	// The control: a pull request IS asked for them, so the count above is
	// about the run target and not about a fake that never answers twice.
	g := newFakeGitHub(t, "ok")
	if _, err := apiFetcher(g.client())(pr{Repo: "a/b", Number: 7}); err != nil {
		t.Fatal(err)
	}
	if calls := g.requests(); len(calls) != 2 || calls[0] != "POST /graphql" ||
		calls[1] != "GET /repos/a/b/actions/runs?head_sha="+helperSHA+"&per_page=100" {
		t.Errorf("a pull request's calls were %q, want the query then the runs", calls)
	}
}
