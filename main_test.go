package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// THE DEFECT THIS TOOL EXISTS FOR, stated as a test.
//
// A conflicted pull request gets no merge ref, so no workflow runs for it
// and its check list stays empty — and an empty list has nothing pending.
// The waiter this replaces asked "is anything pending?", got "no", and
// announced success on four pull requests that had never been built.
func TestAnEmptyCheckListIsNeverAPass(t *testing.T) {
	v, why := assess(pr{Mergeable: "MERGEABLE"}, 1)
	if v != waiting {
		t.Fatalf("an empty rollup gave %v (%s), want waiting", v, why)
	}
}

// And the same list is empty while a workflow that fails to PARSE reports
// nothing at all — indistinguishable, from here, from one not yet started.
// Both must keep the waiter waiting rather than let it conclude.
func TestMinChecksHoldsOutForTheWholeSuite(t *testing.T) {
	p := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Name: "actionlint", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}}
	if v, _ := assess(p, 1); v != passed {
		t.Errorf("one green check with -min-checks 1 = %v, want passed", v)
	}
	if v, why := assess(p, 9); v != waiting {
		t.Errorf("one green check with -min-checks 9 = %v (%s), want waiting", v, why)
	}
}

// A CONFLICTING pull request keeps the ticks it earned on the OLD base, so
// it can look complete and entirely green while nothing has been built
// against what would actually land. Conflict is read BEFORE the checks, and
// it is a failure, not something to wait out.
func TestAConflictedPullRequestIsNotAPassEvenWhenGreen(t *testing.T) {
	p := pr{Mergeable: "CONFLICTING", Rollup: []entry{
		{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "vet", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}}
	v, why := assess(p, 1)
	if v != failed {
		t.Fatalf("conflicting + all green = %v, want failed", v)
	}
	if !strings.Contains(why, "rebase") {
		t.Errorf("the reason does not say what to do: %q", why)
	}
}

// A StatusContext — the old commit status API, still used by third-party
// services — carries NEITHER status NOR conclusion; it has state. A waiter
// testing `status != "COMPLETED"` finds it pending forever and waits out its
// timeout on a pull request that is finished and green.
func TestAStatusContextIsNotPendingForever(t *testing.T) {
	p := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Typename: "StatusContext", Context: "ci/external", State: "SUCCESS"},
		{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}}
	v, why := assess(p, 1)
	if v != passed {
		t.Fatalf("a finished StatusContext gave %v (%s), want passed", v, why)
	}
	if !strings.Contains(why, "SUCCESS:2") {
		t.Errorf("the tally lost the context: %q", why)
	}
}

func TestAPendingStatusContextStillWaits(t *testing.T) {
	p := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Typename: "StatusContext", Context: "ci/external", State: "PENDING"},
	}}
	if v, _ := assess(p, 1); v != waiting {
		t.Errorf("a PENDING context = %v, want waiting", v)
	}
}

// CANCELLED IS NOT A PASS. In this fleet a lane is cancelled by concurrency
// starvation, having executed zero steps — exactly the case where a green
// summary would be a lie. NEUTRAL and SKIPPED are passes: a lane that
// excluded itself did its job.
func TestWhichConclusionsCount(t *testing.T) {
	for _, c := range []string{"SUCCESS", "NEUTRAL", "SKIPPED"} {
		p := pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "x", Status: "COMPLETED", Conclusion: c}}}
		if v, why := assess(p, 1); v != passed {
			t.Errorf("%s = %v (%s), want passed", c, v, why)
		}
	}
	for _, c := range []string{"FAILURE", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE", "ERROR", ""} {
		p := pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "x", Status: "COMPLETED", Conclusion: c}}}
		if v, _ := assess(p, 1); v != failed {
			t.Errorf("%q = %v, want failed", c, v)
		}
	}
}

// A red check is named, because "one check failed" on a 25-lane matrix
// sends the reader back to the browser.
func TestAFailureNamesTheLane(t *testing.T) {
	p := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Name: "test (ubuntu-latest)", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "test (windows-latest)", Status: "COMPLETED", Conclusion: "FAILURE"},
	}}
	v, why := assess(p, 1)
	if v != failed {
		t.Fatalf("got %v, want failed", v)
	}
	if !strings.Contains(why, "test (windows-latest)=FAILURE") {
		t.Errorf("the failing lane is not named: %q", why)
	}
}

// Mergeability is computed lazily, and is UNKNOWN for seconds after a push.
// Green checks plus UNKNOWN is not yet an answer about whether it can land.
func TestUnknownMergeabilityKeepsWaiting(t *testing.T) {
	p := pr{Mergeable: "UNKNOWN", Rollup: []entry{
		{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}}
	if v, why := assess(p, 1); v != waiting {
		t.Errorf("UNKNOWN mergeability = %v (%s), want waiting", v, why)
	}
}

// An already merged pull request is not something to wait for, and a closed
// one will never go green. Neither should burn a timeout.
func TestAClosedOrMergedPullRequestSettlesAtOnce(t *testing.T) {
	if v, _ := assess(pr{State: "MERGED"}, 1); v != passed {
		t.Errorf("MERGED = %v, want passed", v)
	}
	if v, _ := assess(pr{State: "CLOSED"}, 1); v != failed {
		t.Errorf("CLOSED = %v, want failed", v)
	}
}

func TestParseTarget(t *testing.T) {
	for _, c := range []struct {
		arg, def, repo, branch string
		num                    int
		run                    int64
		bad                    bool
	}{
		// pull requests, unchanged
		{arg: "82", def: "go-pkgx/pkgx", repo: "go-pkgx/pkgx", num: 82},
		{arg: "go-pkgx/bk#311", def: "", repo: "go-pkgx/bk", num: 311},
		{arg: "go-pkgx/bk#311", def: "other/other", repo: "go-pkgx/bk", num: 311},
		{arg: "82", def: "", bad: true},
		{arg: "notanumber", def: "a/b", bad: true},
		{arg: "0", def: "a/b", bad: true},
		{arg: "-3", def: "a/b", bad: true},
		{arg: "a/b/c#1", def: "", bad: true},
		{arg: "b#1", def: "", bad: true},

		// branches, which always carry the @
		{arg: "@main", def: "a/b", repo: "a/b", branch: "main"},
		{arg: "a/b@main", def: "", repo: "a/b", branch: "main"},
		{arg: "a/b@main", def: "other/other", repo: "a/b", branch: "main"},
		{arg: "@release/1.2", def: "a/b", repo: "a/b", branch: "release/1.2"},
		{arg: "@main", def: "", bad: true}, // no repository anywhere
		{arg: "a/b@", def: "", bad: true},  // nothing after the @
		{arg: "a/b/c@main", def: "", bad: true},

		// workflow runs, which always carry the !
		{arg: "!40237685388", def: "a/b", repo: "a/b", run: 40237685388},
		{arg: "a/b!40237685388", def: "", repo: "a/b", run: 40237685388},
		{arg: "a/b!40237685388", def: "other/other", repo: "a/b", run: 40237685388},
		{arg: "!1", def: "a/b", repo: "a/b", run: 1},
		{arg: "!40237685388", def: "", bad: true}, // no repository anywhere
		{arg: "a/b!", def: "", bad: true},         // nothing after the !
		{arg: "a/b/c!1", def: "", bad: true},
		{arg: "!0", def: "a/b", bad: true},
		{arg: "!-3", def: "a/b", bad: true},
		{arg: "!notanumber", def: "a/b", bad: true},
		// ⛔ ELEVEN DIGITS AND CLIMBING: a run id overflows a 32-bit int,
		// and Atoi would have made every real id an error on a 32-bit
		// build — the platforms this fleet publishes for include some.
		{arg: "!9223372036854775807", def: "a/b", repo: "a/b", run: 9223372036854775807},
	} {
		got, err := parseTarget(c.arg, c.def)
		if c.bad {
			if err == nil {
				t.Errorf("parseTarget(%q, %q) = %s, want an error", c.arg, c.def, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseTarget(%q, %q): %v", c.arg, c.def, err)
			continue
		}
		if got.Repo != c.repo || got.Number != c.num || got.Branch != c.branch || got.Run != c.run {
			t.Errorf("parseTarget(%q, %q) = {repo:%s num:%d branch:%s run:%d}, want {repo:%s num:%d branch:%s run:%d}",
				c.arg, c.def, got.Repo, got.Number, got.Branch, got.Run, c.repo, c.num, c.branch, c.run)
		}
	}
}

// A mistyped pull request number must stay an error rather than becoming a
// wait on a branch nobody named -- which is why the @ is required, and the
// message says so.
func TestAMistypedNumberIsNotTakenForABranch(t *testing.T) {
	_, err := parseTarget("8two", "a/b")
	if err == nil {
		t.Fatal(`parseTarget("8two") was accepted; it has to be refused`)
	}
	if !strings.Contains(err.Error(), "@8two") {
		t.Errorf("the error does not say how to ask for a branch: %v", err)
	}
}

// A branch and a pull request print differently, because a log line saying
// which one was waited on is the only record afterwards.
func TestATargetSaysWhichKindItIs(t *testing.T) {
	if got := (pr{Repo: "a/b", Number: 7}).String(); got != "a/b#7" {
		t.Errorf("pull request prints %q", got)
	}
	if got := (pr{Repo: "a/b", Branch: "main"}).String(); got != "a/b@main" {
		t.Errorf("branch prints %q", got)
	}
}

// The loop itself: it must keep asking while a pull request is unsettled,
// and stop the moment it is.
func TestTheWaiterPollsUntilItSettles(t *testing.T) {
	calls := 0
	w := testWaiter(t, func(pr) (pr, error) {
		calls++
		if calls < 3 {
			return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "IN_PROGRESS"}}}, nil
		}
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}}}, nil
	})
	out := &strings.Builder{}
	w.out = out
	if !w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatalf("wait said no: %s", out)
	}
	if calls != 3 {
		t.Errorf("asked %d times, want 3", calls)
	}
	if !strings.Contains(out.String(), "a/b#1 PASS") {
		t.Errorf("output = %q", out)
	}
}

// A pull request that never settles must end as a FAILURE, not as a pass
// and not as a hang: the timeout is an answer about the pull request.
func TestATimeoutIsAFailure(t *testing.T) {
	now := time.Unix(0, 0)
	w := testWaiter(t, func(pr) (pr, error) {
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "QUEUED"}}}, nil
	})
	w.now = boundedNow(t, &now)
	w.sleep = boundedSleep(t, &now, 0)
	w.interval = time.Minute
	w.timeout = 3 * time.Minute
	out := &strings.Builder{}
	w.out = out
	if w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatal("a pull request that never finished was reported as a pass")
	}
	if !strings.Contains(out.String(), "TIMEOUT") {
		t.Errorf("output = %q", out)
	}
}

// One red pull request among several must sink the whole run, and the
// others must still be reported rather than abandoned.
func TestOneFailureSinksTheRunAndTheRestAreStillReported(t *testing.T) {
	w := testWaiter(t, func(target pr) (pr, error) {
		c := "SUCCESS"
		if target.Number == 2 {
			c = "FAILURE"
		}
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "COMPLETED", Conclusion: c}}}, nil
	})
	out := &strings.Builder{}
	w.out = out
	if w.wait([]pr{{Repo: "a/b", Number: 1}, {Repo: "a/b", Number: 2}, {Repo: "a/b", Number: 3}}) {
		t.Fatal("a run containing a red pull request was reported as a pass")
	}
	for _, want := range []string{"a/b#1 PASS", "a/b#2 FAIL", "a/b#3 PASS"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q missing from %q", want, out)
		}
	}
}

// AN ERROR FROM gh IS NOT A PASS EITHER — not a wait, and not silence.
func TestAFetchErrorIsReportedAndFails(t *testing.T) {
	w := testWaiter(t, func(pr) (pr, error) { return pr{}, errors.New("gh: not authenticated") })
	out := &strings.Builder{}
	w.out = out
	if w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatal("a failed query was reported as a pass")
	}
	if !strings.Contains(out.String(), "not authenticated") {
		t.Errorf("the reason was swallowed: %q", out)
	}
}

func testWaiter(t *testing.T, f fetcher) waiter {
	return waiter{
		fetch:    f,
		interval: 0,
		// ⛔ A TIMEOUT ONLY EVER BOUNDS THE WRONG CASE. This waiter polls with
		// no interval and no sleep, so every test that passes finishes on its
		// first read and never looks at the clock: the only run that reaches
		// this value is one where the verdict never arrives. An hour here made
		// such a run spin for an hour of real time, which is how a broken
		// entry.done() showed up as a suite that hangs rather than a suite
		// that fails — a hang names no line, and the mutation sweep could only
		// report HUNG for it. Seconds say the same thing in the same words.
		timeout:   5 * time.Second,
		minChecks: 1,
		out:       os.Stdout,
		sleep:     boundedRealSleep(t, 30*time.Second),
		now:       boundedRealNow(t, 30*time.Second),
	}
}

// ⛔ A RUN STILL GOING IS NEVER A PASS, which is the whole reason this
// target exists. Measured 2026-10-25: `gh run watch` returned three times
// while the run was in progress, and the conclusion read next did not
// exist yet — a build still compiling, reported as a build that failed.
//
// The bodies here are what the REST API answers, so this covers the reshape
// and the judgement together: a decoder that forgot to uppercase, or that let
// a null conclusion through, lands on these cases rather than in a run.
func TestARunStillGoingIsNotAPass(t *testing.T) {
	const inProgress = `{"name":"build","status":"in_progress","conclusion":null,"head_sha":"` + helperSHA + `"}`
	const queued = `{"name":"build","status":"queued","conclusion":null,"head_sha":"` + helperSHA + `"}`

	for _, body := range []string{inProgress, queued} {
		p, err := decodeRun([]byte(body), pr{Repo: "a/b", Run: 40237685388})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if p.Run != 40237685388 || p.String() != "a/b!40237685388" {
			t.Errorf("the run was lost on the way back: %+v / %s", p, p)
		}
		if v, _ := assess(p, 1); v != waiting {
			t.Errorf("a run that has not finished assessed as %v, want waiting:\n%s", v, body)
		}
	}

	// And the finished ones answer, in both directions.
	for _, c := range []struct {
		concl string
		want  verdict
	}{{"SUCCESS", passed}, {"FAILURE", failed}, {"CANCELLED", failed}, {"TIMED_OUT", failed}} {
		body := `{"name":"build","status":"completed","conclusion":"` + strings.ToLower(c.concl) + `","head_sha":"` + helperSHA + `"}`
		p, err := decodeRun([]byte(body), pr{Repo: "a/b", Run: 1})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if v, _ := assess(p, 1); v != c.want {
			t.Errorf("a %s run assessed as %v, want %v", c.concl, v, c.want)
		}
	}
}

// ⛔ LOWERCASE IS WHAT THE REST API ACTUALLY ANSWERS, and entry.done() tests
// the GraphQL spelling COMPLETED. Left unconverted a finished run looks
// unfinished forever — prwait would wait out its timeout on a green build,
// which is this target's failure mode with the sign reversed. decodeRun
// upcases; this is the test that says why.
func TestTheRunReshapeMustUppercase(t *testing.T) {
	lower := `{"name":"build","status":"completed","conclusion":"success","head_sha":"` + helperSHA + `"}`
	p, err := decodeRun([]byte(lower), pr{Repo: "a/b", Run: 1})
	if err != nil {
		t.Fatalf("decodeRun: %v", err)
	}
	if len(p.Rollup) != 1 || p.Rollup[0].Status != "COMPLETED" || p.Rollup[0].Conclusion != "SUCCESS" {
		t.Fatalf("the run was not upcased: %+v", p.Rollup)
	}
	if p.Rollup[0].Name != "build (run)" || p.HeadRefOid != helperSHA {
		t.Errorf("the run lost its name or its commit: %+v", p)
	}
	if v, _ := assess(p, 1); v != passed {
		t.Error("a finished green run was not a pass")
	}
	// The null a running job really sends must stay empty, not become "NULL".
	run, err := decodeRun([]byte(`{"name":"build","status":"in_progress","conclusion":null,"head_sha":"`+helperSHA+`"}`), pr{Repo: "a/b", Run: 1})
	if err != nil {
		t.Fatal(err)
	}
	if run.Rollup[0].Conclusion != "" {
		t.Errorf("a null conclusion became %q", run.Rollup[0].Conclusion)
	}
}

func TestDecodeRunRefusesNonsense(t *testing.T) {
	if _, err := decodeRun([]byte("not json"), pr{Repo: "a/b", Run: 7}); err == nil {
		t.Fatal("garbage decoded without complaint")
	}
	if _, err := decodeBranch([]byte("not json"), pr{Repo: "a/b", Branch: "main"}); err == nil {
		t.Fatal("garbage decoded without complaint")
	}
}

// THE REQUEST PATH, end to end, against a fake GitHub: what the client sends
// is what catches a wrong path or a lost repository, which no amount of
// testing assess() can see.
func TestFetcherReadsAPullRequestAndItsRuns(t *testing.T) {
	f := newFakeGitHub(t, "green")
	f.runs = `[{"name":"ci","workflow_id":1,"event":"push","run_number":3,"status":"completed","conclusion":"success"}]`
	p, err := apiFetcher(f.client())(pr{Repo: "go-pkgx/pkgx", Number: 82})
	if err != nil {
		t.Fatalf("apiFetcher: %v", err)
	}
	if p.Mergeable != "MERGEABLE" || len(p.Rollup) != 1 || p.Rollup[0].Name != "test" {
		t.Fatalf("got %+v", p)
	}
	if p.Repo != "go-pkgx/pkgx" || p.Number != 82 {
		t.Errorf("the target was lost: %+v", p)
	}
	// AND THE SECOND CALL, bound to the head commit. A verdict about a branch
	// name or a pull request number is a verdict about whatever moved there
	// while the wait was running.
	if len(p.Runs) != 1 {
		t.Fatalf("the workflow runs for the head commit were not read: %+v", p.Runs)
	}
	calls := f.requests()
	wantRuns := "GET /repos/go-pkgx/pkgx/actions/runs?head_sha=" + helperSHA + "&per_page=100"
	if len(calls) != 2 || calls[0] != "POST /graphql" || calls[1] != wantRuns {
		t.Errorf("the calls were %q, want the query then %s", calls, wantRuns)
	}
}

// ⛔ WITHOUT A HEAD COMMIT THERE IS NOTHING TO BIND A VERDICT TO. An answer
// that carries no SHA is refused rather than judged on its checks alone,
// because the alternative is a pass attributed to a commit nobody named —
// and the checks in that answer are green, so judging them would pass.
//
// Through the REAL fetcher, not through a copy of its rule: a test that
// re-implements the check it is checking passes whatever the code does.
func TestNoHeadCommitIsRefusedRatherThanJudged(t *testing.T) {
	f := newFakeGitHub(t, "nosha")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err == nil {
		t.Fatal("an answer with no head commit was accepted")
	}
	if !strings.Contains(err.Error(), "head commit") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// A GREEN RUNS QUERY THAT CANNOT BE READ IS NOT A PASS. It is a fetch error,
// which the waiter retries and never counts as evidence — the same rule the
// check query already follows.
func TestAnUnreadableRunsAnswerIsAnErrorNotAnAbsence(t *testing.T) {
	f := newFakeGitHub(t, "badruns")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err == nil {
		t.Fatal("an unreadable runs answer passed for no runs at all")
	}
	if !strings.Contains(err.Error(), "workflow runs") {
		t.Errorf("the error does not say which query failed: %v", err)
	}
}

func TestFetcherReportsAFailingQuery(t *testing.T) {
	f := newFakeGitHub(t, "fail")
	_, err := apiFetcher(f.client())(pr{Repo: "a/b", Number: 1})
	if err == nil {
		t.Fatal("a query GitHub refused was not reported")
	}
	// GitHub's own words, not just a status: "no pull requests found" and
	// "not authenticated" need different actions from the reader.
	if !strings.Contains(err.Error(), "could not resolve to a PullRequest") {
		t.Errorf("GitHub's message was lost: %v", err)
	}
}

func TestMain(m *testing.M) {
	// A copy of this binary NAMED gh is the trap of TestPrwaitNeverRunsGh: it
	// records that it was run and fails, whatever the environment says.
	if b := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); b == "gh" {
		if p := os.Getenv("TRAP_MARKER"); p != "" {
			_ = os.WriteFile(p, []byte(strings.Join(os.Args, " ")), 0o644)
		}
		os.Exit(97)
	}
	switch os.Getenv("PRWAIT_HELPER") {
	case "":
		os.Exit(m.Run())
	case "exitnow":
		// A process that exists long enough to be started and reaped, so that
		// `alive` can be asked about a PID that is certainly gone rather than
		// about a number assumed to be free. See registry_test.go.
		os.Exit(0)
	case "main":
		mainHelper()
	default:
		fmt.Fprintln(os.Stderr, "unknown PRWAIT_HELPER mode")
		os.Exit(2)
	}
}

// A THRESHOLD MEANT FOR ANOTHER REPOSITORY, which is what one -min-checks
// across a whole run produces. Observed: four Go repositories with 20+
// lanes each and one docs repository with 2, under -min-checks 20. The docs
// pull request was finished and green, and the waiter sat on it to the
// timeout repeating "2 checks, want at least 20" without ever saying those
// 2 were DONE.
//
// It must still WAIT — a threshold that gave up would be a threshold that
// passes an incomplete list, which is the defect this tool exists for. What
// changes is the reason: "more are coming" and "this is all there will ever
// be" are different situations and only the caller can act on the second.
func TestAThresholdMeantForAnotherRepositoryIsSaidOutLoud(t *testing.T) {
	complete := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Name: "docs", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "links", Status: "COMPLETED", Conclusion: "SKIPPED"},
	}}
	v, why := assess(complete, 20)
	if v != waiting {
		t.Fatalf("a short-but-complete list gave %v, want waiting — the threshold must hold", v)
	}
	if !strings.Contains(why, "all finished") || !strings.Contains(why, "-min-checks") {
		t.Errorf("the reason does not distinguish a finished list from a growing one: %q", why)
	}

	// AND THE ORDINARY CASE KEEPS THE ORDINARY REASON: with something still
	// running, more really are coming and the hint would be wrong.
	growing := pr{Mergeable: "MERGEABLE", Rollup: []entry{
		{Name: "docs", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "build", Status: "IN_PROGRESS"},
	}}
	if _, why := assess(growing, 20); strings.Contains(why, "all finished") {
		t.Errorf("a list with a running check was called finished: %q", why)
	}
}

// A FETCH ERROR IS OFTEN WEATHER. Observed in one 25-minute wait: an HTTP
// 401 from GitHub, then minutes later `fork/exec: resource temporarily
// unavailable` because a peer session had the machine at load 576. Neither
// says anything about the pull request, and both used to kill the run.
func TestATransientQueryFailureIsRetried(t *testing.T) {
	calls := 0
	w := testWaiter(t, func(pr) (pr, error) {
		calls++
		if calls <= 2 {
			return pr{}, errors.New("fork/exec gh: resource temporarily unavailable")
		}
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{
			{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		}}, nil
	})
	out := &strings.Builder{}
	w.out = out
	if !w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatalf("two blips sank the run: %s", out)
	}
	// AND IT SAYS SO. A retry nobody can see is indistinguishable from a
	// waiter that is simply slow.
	if !strings.Contains(out.String(), "asking again") {
		t.Errorf("the retries were silent: %q", out)
	}
}

// BUT IT IS STILL NEVER A PASS. Errors that do not stop are a wall, not
// weather, and waiting them out in silence is the failure this tool exists
// to refuse.
func TestPersistentQueryFailureStillFails(t *testing.T) {
	calls := 0
	w := testWaiter(t, func(pr) (pr, error) {
		calls++
		return pr{}, errors.New("gh: not authenticated")
	})
	out := &strings.Builder{}
	w.out = out
	if w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatal("a query that never succeeded was reported as a pass")
	}
	if calls > 5 {
		// A LITERAL, not fetchRetries. Comparing the behaviour to the very
		// constant that governs it is a witness that cannot see the constant
		// change: mutate set fetchRetries to 1000 and this test, reading
		// fetchRetries, agreed with it and passed. The bound here is a
		// judgement — "a handful, not a hundred" — and it has to be written
		// down independently or it is not asserted at all.
		t.Errorf("asked %d times before giving up; a transient-error retry must not become a wait", calls)
	}
	if !strings.Contains(out.String(), "not authenticated") {
		t.Errorf("the reason was swallowed: %q", out)
	}
}

// CONSECUTIVE, NOT CUMULATIVE: a blip, then success, then another blip is
// weather twice over and must not add up to a wall.
func TestTheRetryCounterResetsOnSuccess(t *testing.T) {
	calls := 0
	w := testWaiter(t, func(pr) (pr, error) {
		calls++
		switch calls {
		case 1, 3, 5:
			return pr{}, errors.New("blip")
		case 2, 4:
			return pr{Mergeable: "MERGEABLE", Rollup: []entry{{Name: "test", Status: "QUEUED"}}}, nil
		}
		return pr{Mergeable: "MERGEABLE", Rollup: []entry{
			{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		}}, nil
	})
	out := &strings.Builder{}
	w.out = out
	if !w.wait([]pr{{Repo: "a/b", Number: 1}}) {
		t.Fatalf("three separated blips sank the run: %s", out)
	}
}

// TestFetcherAsksForABranchThroughGraphQL: the branch path must send the
// graphql query with owner, name and the full ref as variables, because a
// lost variable would produce a valid-looking answer with an empty rollup,
// which -min-checks would catch but only as "0 checks" -- so the request is
// asserted here, where the cause is visible.
func TestFetcherAsksForABranchThroughGraphQL(t *testing.T) {
	f := newFakeGitHub(t, "green")
	p, err := apiFetcher(f.client())(pr{Repo: "go-pkgx/pkgx", Branch: "main"})
	if err != nil {
		t.Fatalf("apiFetcher on a branch: %v", err)
	}
	if len(p.Rollup) != 1 {
		t.Fatalf("the branch's checks were lost: %+v", p)
	}
	if f.lastVars["owner"] != "go-pkgx" || f.lastVars["name"] != "pkgx" || f.lastVars["ref"] != "refs/heads/main" {
		t.Errorf("the variables were %v", f.lastVars)
	}
	if calls := f.requests(); len(calls) == 0 || calls[0] != "POST /graphql" {
		t.Errorf("a branch was not asked for through graphql: %q", calls)
	}
	// The reference must survive the round trip, or a multi-target run cannot
	// say which answer belonged to which.
	if p.Branch != "main" || p.Repo != "go-pkgx/pkgx" || p.Number != 0 {
		t.Errorf("the target was lost: %+v", p)
	}
}

// A branch is neither open nor merged and has nothing to merge into, so the
// branch query SUPPLIES state and mergeable rather than reading them. What
// that buys is not "it passes" -- an answer with both fields empty passes too,
// since assess only waits on the literal "UNKNOWN" -- but that a branch can
// never be mistaken for a pull request that is merged, closed or conflicted,
// each of which settles the wait on the spot and for the wrong reason.
//
// So the values are pinned against those four arms, which is what they are
// actually for.
func TestABranchIsNotMistakenForAFinishedPullRequest(t *testing.T) {
	const body = `{"repository":{"ref":{"target":{"oid":"` + helperSHA + `",` +
		`"statusCheckRollup":{"contexts":{"nodes":[` +
		`{"__typename":"CheckRun","name":"ci","status":"COMPLETED","conclusion":"SUCCESS"}]}},` +
		`"associatedPullRequests":{"nodes":[]}}}}}`
	p, err := decodeBranch([]byte(body), pr{Repo: "a/b", Branch: "main"})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if p.State == "MERGED" || p.State == "CLOSED" {
		t.Errorf("the branch query reports state %q, which assess settles on at once", p.State)
	}
	if p.Mergeable == "CONFLICTING" {
		t.Error(`the branch query reports CONFLICTING, which assess fails on at once`)
	}
	if p.Mergeable == "UNKNOWN" {
		t.Error("the branch query reports UNKNOWN, which assess waits on forever for a branch")
	}
	if v, why := assess(p, 1); v != passed {
		t.Fatalf("a green branch gave %v (%s)", v, why)
	}
	// And the four values that WOULD derail it, so the choice above is shown
	// to be a choice: each of these settles the wait without looking at the
	// checks, or waits on a mergeability a branch will never have.
	for _, bad := range []pr{
		{State: "MERGED"}, {State: "CLOSED"},
		{Mergeable: "CONFLICTING"}, {Mergeable: "UNKNOWN"},
	} {
		bad.Rollup = p.Rollup
		bad.Repo, bad.Branch = "a/b", "main"
		if v, _ := assess(bad, 1); v == passed && bad.State != "MERGED" {
			t.Errorf("%+v passed; it should not", bad)
		}
	}
}
