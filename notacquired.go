package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ⛔ NOT-ACQUIRED: a job GitHub never gave a runner. fleettools#363 recorded it
// from 2026-11-18: `test (macos-latest)` sat queued 15 minutes, then ended
// `cancelled` with no step, no runner and the annotation "The job was not
// acquired by Runner of type hosted even after multiple attempts". Read as a
// plain CANCELLED it looks like a failure of the code under test; it is a
// failure of capacity, and a re-run is the remedy.
//
// ⛔ IT IS A REPORT, NEVER A PASS. NOT-ACQUIRED is not accepted by judge.Ok, so
// the verdict stays red and the exit status 1; only the NAME changes, and the
// cause is printed beside it.
//
// ⛔ THE SIGNATURE IS FIVE FACTS TOGETHER, none alone: the job is cancelled,
// has no steps, runner_id 0, runner_name "", AND carries a failure annotation
// containing "not acquired by Runner". A cancel by concurrency also has no
// steps sometimes, so the shape alone is not enough; the annotation alone is
// not read at all for a job whose shape differs (that bounds the extra calls:
// annotations are fetched only for jobs that already match).
//
// References, opened 2026-12-17:
//
//	docs.github.com/en/rest/checks/runs#list-check-run-annotations
//	  GET /repos/{o}/{r}/check-runs/{check_run_id}/annotations (message, annotation_level)
//	docs.github.com/en/rest/actions/workflow-jobs  GET .../actions/runs/{id}/jobs

// notAcquiredConclusion is the conclusion such a job is reported under.
const notAcquiredConclusion = "NOT-ACQUIRED"

// notAcquiredText is the part of the annotation that names the state.
const notAcquiredText = "not acquired by Runner"

// job is the part of a workflow job this file reads.
type job struct {
	ID         int64             `json:"id"`
	Name       string            `json:"name"`
	Conclusion string            `json:"conclusion"`
	RunnerID   int64             `json:"runner_id"`
	RunnerName string            `json:"runner_name"`
	Steps      []json.RawMessage `json:"steps"`
}

// neverRan is the shape half of the signature.
func (j job) neverRan() bool {
	return j.Conclusion == "cancelled" && len(j.Steps) == 0 && j.RunnerID == 0 && j.RunnerName == ""
}

type annotation struct {
	Message string `json:"message"`
	Level   string `json:"annotation_level"`
}

// hasNotAcquired is the annotation half of the signature: a FAILURE-level
// annotation (a notice with the same words is not the state).
func hasNotAcquired(as []annotation) bool {
	for _, a := range as {
		if a.Level == "failure" && strings.Contains(a.Message, notAcquiredText) {
			return true
		}
	}
	return false
}

// notAcquiredJobs maps the id of each job of run that was never given a runner
// to its name. It asks for annotations only for jobs whose shape already
// matches.
//
// The jobs are read as ONE page of 100 (per_page=100, no pagination): a run
// with more jobs leaves the rest CANCELLED, which is the old report and never
// a pass, and a full page returns an error saying the rest was not read. The endpoint's default filter=latest returns the latest attempt.
func notAcquiredJobs(c *apiClient, repo string, runID int64) (map[int64]string, error) {
	out, _, err := c.get(fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repoPath(repo), runID))
	if err != nil {
		return nil, fmt.Errorf("github: %s: jobs of run %d: %v", repo, runID, err)
	}
	var reply struct {
		Jobs json.RawMessage `json:"jobs"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return nil, fmt.Errorf("%s: cannot read the jobs of run %d: %w", repo, runID, err)
	}
	if len(reply.Jobs) == 0 || string(reply.Jobs) == "null" {
		// A 200 that carries no jobs list is not "no job was refused".
		return nil, fmt.Errorf("%s: the answer for the jobs of run %d has no jobs field", repo, runID)
	}
	var list []job
	if err := json.Unmarshal(reply.Jobs, &list); err != nil {
		return nil, fmt.Errorf("%s: cannot read the jobs of run %d: %w", repo, runID, err)
	}
	names := map[int64]string{}
	var partial []error
	for _, j := range list {
		if !j.neverRan() {
			continue
		}
		body, _, err := c.get(fmt.Sprintf("/repos/%s/check-runs/%d/annotations?per_page=100", repoPath(repo), j.ID))
		if err != nil {
			return nil, fmt.Errorf("github: %s: annotations of job %d: %v", repo, j.ID, err)
		}
		var as []annotation
		if err := json.Unmarshal(body, &as); err != nil {
			return nil, fmt.Errorf("%s: cannot read the annotations of job %d: %w", repo, j.ID, err)
		}
		if as == nil {
			// A literal null decodes to a nil slice with no error, and an empty
			// list decodes to a non-nil one: nil is no answer, never "no annotation".
			return nil, fmt.Errorf("%s: cannot read the annotations of job %d: the body is not a list", repo, j.ID)
		}
		if hasNotAcquired(as) {
			names[j.ID] = j.Name
		} else if len(as) >= pageSize {
			partial = append(partial, fmt.Errorf("%s: job %d has %d annotations or more, the rest was not read", repo, j.ID, pageSize))
		}
	}
	if len(list) >= pageSize {
		partial = append(partial, fmt.Errorf("%s: run %d has %d jobs or more, the rest was not read", repo, runID, pageSize))
	}
	// ⛔ A full page is not a complete answer: the names found are returned WITH
	// an error saying the rest was not read, never in silence.
	return names, errors.Join(partial...)
}

// pageSize is the per_page of the jobs and annotations reads; a page this full
// may have more behind it.
const pageSize = 100

// apiClassifier is the waiter's classify: it reads the cause of a red target.
func apiClassifier(c *apiClient) func(*pr) error {
	return func(p *pr) error { return markNotAcquired(c, p) }
}

// redRun is a finished run that ended red. ⛔ A run with a never-acquired job
// ends `failure` as often as `cancelled` (go-authn/bridge run 44318329712: one
// cancelled job, no runner, no step; the run is `failure`), so both are read.
func redRun(r wfrun) bool {
	return strings.EqualFold(r.Status, "completed") &&
		(strings.EqualFold(r.Conclusion, "cancelled") || strings.EqualFold(r.Conclusion, "failure"))
}

// markNotAcquired reads, for each finished red run, which of its jobs were
// never acquired (the per-job signature stays mandatory: a failed run with no
// such job is read, not labelled), records them on the run, and renames their
// rollup entries. A green or still-going run costs no request. A run whose
// read fails is skipped, the others are still read, and the errors are
// returned together: the caller reports them as UNREAD and the verdict stays
// red. A quota refusal ends the reads: the next call would be refused too.
func markNotAcquired(c *apiClient, p *pr) error {
	var errs []error
	for i := range p.Runs {
		r := &p.Runs[i]
		if !redRun(*r) {
			continue
		}
		jobs, err := notAcquiredJobs(c, p.Repo, r.ID)
		if err != nil {
			errs = append(errs, err)
			if looksLikeQuota(err.Error()) {
				break
			}
			if jobs == nil {
				continue
			}
			// A partial read: what was found is applied, the error says what was not.
		}
		r.NotAcquired = r.NotAcquired[:0]
		for _, n := range jobs {
			r.NotAcquired = append(r.NotAcquired, n)
		}
		slices.Sort(r.NotAcquired)
		applyNotAcquired(p.Rollup, jobs)
	}
	return errors.Join(errs...)
}

// applyNotAcquired renames the CANCELLED check runs whose id IS one of the jobs.
//
// ⛔ BY ID, NEVER BY NAME: two workflows can both call a job "test", and one of
// them cancelled by concurrency must not borrow the other's state. A check run's
// databaseId is its job's id.
func applyNotAcquired(rollup []entry, jobs map[int64]string) {
	for i, e := range rollup {
		if e.Typename != "CheckRun" || e.Conclusion != "CANCELLED" || e.DatabaseID == 0 {
			continue
		}
		if _, ok := jobs[e.DatabaseID]; ok {
			rollup[i].Conclusion = notAcquiredConclusion
		}
	}
}

// notAcquiredAdvice names the cause under a FAIL line.
func notAcquiredAdvice(runs []wfrun) []string {
	var out []string
	for _, r := range runs {
		for _, n := range r.NotAcquired {
			out = append(out, fmt.Sprintf("  ⛔ %s (run %d) is NOT-ACQUIRED: GitHub never gave it a runner (no step ran, no runner assigned, annotation %q). This is runner capacity, not the code under test, and it is still NOT a pass: re-run the job.",
				n, r.ID, notAcquiredText))
		}
	}
	return out
}
