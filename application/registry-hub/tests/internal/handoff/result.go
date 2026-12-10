package handoff

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const (
	SmokeScenario      = "runner-smoke"
	Namespace          = "develop"
	Context            = "case-runner"
	Container          = "case-runner"
	RunLabel           = "rh-test-run"
	RoleLabel          = "rh-test-role"
	RoundLabel         = "rh-test-round"
	ReleaseAnnotation  = "registry-hub.io/test-release"
	RevisionAnnotation = "registry-hub.io/runner-revision"
	TerminationLimit   = 3800
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var imagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]+@(sha256:[0-9a-f]{64})$`)

func CommitOK(commit string) bool { return commitPattern.MatchString(commit) }
func ImageDigest(image string) string {
	if match := imagePattern.FindStringSubmatch(image); match != nil {
		return match[1]
	}
	return ""
}

type CaseSummary struct {
	Name               string `json:"name"`
	Total              int    `json:"total"`
	Passed             int    `json:"passed"`
	Failed             int    `json:"failed"`
	BlockedEnvironment int    `json:"blockedEnvironment"`
	Blocked            int    `json:"blocked,omitempty"`
	NotRun             int    `json:"notRun,omitempty"`
	DurationSec        int64  `json:"durationSec"`
}

type CaseDetail struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type Evidence struct {
	PodLabelSelector string `json:"podLabelSelector"`
	SceneRetained    bool   `json:"sceneRetained"`
}

type Result struct {
	RunID              string        `json:"runId"`
	RepoCommit         string        `json:"repoCommit"`
	RunnerImageDigest  string        `json:"runnerImageDigest"`
	ExitCode           int           `json:"exitCode"`
	TotalDurationSec   int64         `json:"totalDurationSec"`
	Cases              []CaseSummary `json:"cases"`
	Evidence           Evidence      `json:"evidence"`
	CaseDetails        []CaseDetail  `json:"caseDetails,omitempty"`
	OmittedCaseDetails int           `json:"omittedCaseDetails,omitempty"`
}

func Summarize(report testkit.RunRecord, started time.Time, code int) Result {
	result := Result{RunID: report.ID, RepoCommit: report.GitRevision, RunnerImageDigest: report.RunnerImageDigest,
		ExitCode: code, TotalDurationSec: int64(time.Since(started) / time.Second),
		Evidence: Evidence{PodLabelSelector: RunLabel + "=" + report.ID, SceneRetained: true}}
	summary := CaseSummary{Name: report.ScenarioID, Total: len(report.Plan), DurationSec: result.TotalDurationSec}
	for _, name := range report.Plan {
		status := report.Cases[name].Status
		switch status {
		case "passed":
			summary.Passed++
		case "failed", "timeout":
			summary.Failed++
		case "blocked-environment":
			summary.BlockedEnvironment++
		case "blocked":
			summary.Blocked++
		default:
			summary.NotRun++
		}
		result.CaseDetails = append(result.CaseDetails, CaseDetail{Name: name, Status: status})
	}
	result.Cases = []CaseSummary{summary}
	return result
}

func (result Result) Encode() ([]byte, error) {
	for {
		data, err := json.Marshal(result)
		if err != nil || len(data) <= TerminationLimit {
			return data, err
		}
		if len(result.CaseDetails) == 0 {
			return nil, fmt.Errorf("termination summary exceeds %d bytes", TerminationLimit)
		}
		result.CaseDetails = result.CaseDetails[:len(result.CaseDetails)-1]
		result.OmittedCaseDetails++
	}
}

func Decode(data string, runID, scenario, revision, digest string, code int) (Result, error) {
	var result Result
	if len(data) > TerminationLimit || json.Unmarshal([]byte(data), &result) != nil ||
		result.RunID != runID || result.RepoCommit != revision || result.RunnerImageDigest != digest ||
		result.ExitCode != code || code < 0 || code > 2 || len(result.Cases) != 1 || result.Cases[0].Name != scenario ||
		result.Evidence.PodLabelSelector != RunLabel+"="+runID || !result.Evidence.SceneRetained {
		return Result{}, fmt.Errorf("invalid or missing case-runner termination message")
	}
	summary := result.Cases[0]
	if summary.Passed < 0 || summary.Failed < 0 || summary.BlockedEnvironment < 0 || summary.Blocked < 0 || summary.NotRun < 0 ||
		summary.Total != summary.Passed+summary.Failed+summary.BlockedEnvironment+summary.Blocked+summary.NotRun ||
		(code == 0 && (summary.Total == 0 || summary.Passed != summary.Total)) || (code == 1 && summary.Failed == 0) {
		return Result{}, fmt.Errorf("case-runner exit code disagrees with its case summary")
	}
	return result, nil
}
