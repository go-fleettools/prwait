package main

import (
	"encoding/json"
	"fmt"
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

// hasNotAcquired is the annotation half of the signature.
func hasNotAcquired(as []annotation) bool {
	for _, a := range as {
		if strings.Contains(a.Message, notAcquiredText) {
			return true
		}
	}
	return false
}

// notAcquiredJobs names the jobs of run that were never given a runner. It asks
// for annotations only for jobs whose shape already matches.
func notAcquiredJobs(c *apiClient, repo string, runID int64) ([]string, error) {
	out, _, err := c.get(fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repoPath(repo), runID))
	if err != nil {
		return nil, fmt.Errorf("github: %s: jobs of run %d: %v", repo, runID, err)
	}
	var reply struct {
		Jobs []job `json:"jobs"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return nil, fmt.Errorf("%s: cannot read the jobs of run %d: %w", repo, runID, err)
	}
	var names []string
	for _, j := range reply.Jobs {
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
		if hasNotAcquired(as) {
			names = append(names, j.Name)
		}
	}
	return names, nil
}

// markNotAcquired reads, for each finished run that is not green, which of its
// jobs were never acquired, records them on the run, and renames their rollup
// entries. A run that is green or still going costs no request.
func markNotAcquired(c *apiClient, p *pr) error {
	for i := range p.Runs {
		r := &p.Runs[i]
		if !strings.EqualFold(r.Status, "completed") || !strings.EqualFold(r.Conclusion, "cancelled") {
			continue
		}
		names, err := notAcquiredJobs(c, p.Repo, r.ID)
		if err != nil {
			return err
		}
		r.NotAcquired = names
		applyNotAcquired(p.Rollup, names)
	}
	return nil
}

// applyNotAcquired renames the CANCELLED check runs called names.
func applyNotAcquired(rollup []entry, names []string) {
	for i, e := range rollup {
		if e.Typename != "CheckRun" || e.Conclusion != "CANCELLED" {
			continue
		}
		for _, n := range names {
			if e.Name == n {
				rollup[i].Conclusion = notAcquiredConclusion
			}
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
