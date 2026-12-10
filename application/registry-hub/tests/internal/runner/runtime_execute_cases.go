package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func (runtime *Runtime) executeCases(ctx context.Context, leaseErrors <-chan error, stateDir, contextPath string, shared testkit.CaseContext, cases map[string]testkit.Case, plan Plan, report *testkit.RunRecord, runCase func(context.Context, testkit.Case, testkit.CaseContext, string, string) error) (string, error) {
	outputs := make(map[string]testkit.CaseResultFile, len(plan.Order))
	var blockedErrors []error
	for _, caseID := range plan.Order {
		item := cases[caseID]
		started := time.Now().UTC()
		result := testkit.CaseResult{
			Status: "running", StartedAt: started,
			Requirements: append([]string(nil), item.Definition.Requirements...),
		}
		report.Cases[caseID] = result
		failCurrent := func(failure error) (string, error) {
			failure = errors.Join(failure, checkLease(ctx, leaseErrors))
			finished := time.Now().UTC()
			result.Status = "failed"
			if errors.Is(failure, context.DeadlineExceeded) {
				result.Status = "timeout"
			}
			result.FinishedAt = finished
			result.Duration = finished.Sub(started)
			result.Error = failure.Error()
			report.Cases[caseID] = result
			_ = saveRecord(stateDir, *report)
			return caseID, fmt.Errorf("case %s %s: %w", caseID, result.Status, failure)
		}
		if err := checkLease(ctx, leaseErrors); err != nil {
			return failCurrent(err)
		}
		if dependency := environmentBlockedDependency(item, report.Cases); dependency != "" {
			result.Status = "blocked"
			result.Error = fmt.Sprintf("dependency %s did not pass", dependency)
			result.FinishedAt = time.Now().UTC()
			result.Duration = result.FinishedAt.Sub(started)
			report.Cases[caseID] = result
			if err := saveRecord(stateDir, *report); err != nil {
				return caseID, errors.Join(errors.Join(blockedErrors...), err)
			}
			continue
		}
		if err := saveRecord(stateDir, *report); err != nil {
			return caseID, err
		}
		outputDir := filepath.Join(stateDir, "cases", caseID, fmt.Sprintf("attempt-%03d", report.Attempt))
		if err := testkit.EnsurePrivateDir(outputDir); err != nil {
			return failCurrent(err)
		}
		caseContext := shared
		caseContext.CaseID = caseID
		caseContext.OutputDir = outputDir
		clientService, err := runtime.Environment.Service(ctx, shared.Fullname, "registry")
		if err != nil {
			return failCurrent(err)
		}
		adminService, err := runtime.Environment.Service(ctx, shared.Fullname+"-admin", "admin")
		if err != nil {
			return failCurrent(err)
		}
		caseContext.ClientURL = "http://" + clientService.Address
		caseContext.AdminURL = "http://" + adminService.Address
		caseContext.DependencyResults = make(map[string]testkit.CaseResultFile, len(item.Definition.DependsOn))
		for _, dependency := range item.Definition.DependsOn {
			output, exists := outputs[dependency]
			if !exists {
				return failCurrent(fmt.Errorf("case has no successful result from dependency %s", dependency))
			}
			caseContext.DependencyResults[dependency] = output
		}
		if err := testkit.WriteJSONAtomic(contextPath, caseContext); err != nil {
			return failCurrent(err)
		}
		logPath := filepath.Join(outputDir, "case.log")
		outputPath := filepath.Join(outputDir, "result.json")
		processErr := runCase(ctx, item, caseContext, contextPath, logPath)
		caseOutput, err := readCaseOutput(item.Definition, outputPath, processErr)
		if err == nil && caseID == "installation" {
			storageClass, ok := caseOutput.Details["defaultStorageClass"].(string)
			if !ok {
				err = fmt.Errorf("installation result omitted its storage evidence")
			} else {
				report.DefaultStorageClass = storageClass
			}
		}
		finished := time.Now().UTC()
		result = testkit.CaseResult{
			Status: "passed", StartedAt: started, FinishedAt: finished, Duration: finished.Sub(started),
			LogFile: logPath, OutputFile: outputPath,
			Requirements: append([]string(nil), item.Definition.Requirements...),
		}
		if err != nil {
			leaseErr := checkLease(ctx, leaseErrors)
			err = errors.Join(err, leaseErr)
			result.Status = "failed"
			result.Error = err.Error()
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				result.Status = "timeout"
			case caseOutput.Status == caseBlockedEnvironment && leaseErr == nil && !errors.Is(err, context.Canceled):
				result.Status = caseBlockedEnvironment
				result.Error = caseOutput.Error
			}
		}
		report.Cases[caseID] = result
		if err != nil && result.Status != caseBlockedEnvironment {
			_ = testkit.WriteJSONAtomic(outputPath, testkit.CaseResultFile{
				CaseID: caseID, Status: result.Status, StartedAt: started, Finished: finished, Error: result.Error,
			})
		}
		if saveErr := saveRecord(stateDir, *report); saveErr != nil {
			return caseID, errors.Join(errors.Join(blockedErrors...), err, saveErr)
		}
		if err != nil {
			caseErr := fmt.Errorf("case %s %s: %w", caseID, result.Status, err)
			if result.Status != caseBlockedEnvironment {
				return caseID, errors.Join(errors.Join(blockedErrors...), caseErr)
			}
			blockedErrors = append(blockedErrors, caseErr)
			fmt.Printf("BLOCKED-ENVIRONMENT %s (%s)\n", caseID, result.Duration.Round(time.Millisecond))
			continue
		}
		outputs[caseID] = caseOutput
		fmt.Printf("PASS %s (%s)\n", caseID, result.Duration.Round(time.Millisecond))
	}
	return "", errors.Join(blockedErrors...)
}

func environmentBlockedDependency(item testkit.Case, results map[string]testkit.CaseResult) string {
	for _, dependency := range item.Definition.DependsOn {
		switch results[dependency].Status {
		case caseBlockedEnvironment, "blocked":
			return dependency
		}
	}
	return ""
}

func readCaseOutput(definition testkit.Definition, path string, processErr error) (testkit.CaseResultFile, error) {
	var output testkit.CaseResultFile
	readErr := testkit.ReadJSON(path, &output)
	if processErr != nil {
		if readErr == nil && output.CaseID == definition.ID && output.Error != "" &&
			(output.Status == "failed" || output.Status == caseBlockedEnvironment) {
			return output, errors.Join(processErr, errors.New(output.Error))
		}
		return testkit.CaseResultFile{}, processErr
	}
	if readErr != nil {
		return testkit.CaseResultFile{}, fmt.Errorf("read case %s structured result: %w", definition.ID, readErr)
	}
	if output.CaseID != definition.ID || output.Status != "passed" {
		return testkit.CaseResultFile{}, fmt.Errorf("case %s produced an invalid structured result", definition.ID)
	}
	if err := testkit.ValidateCheckResults(definition, output.Checks); err != nil {
		return testkit.CaseResultFile{}, fmt.Errorf("case %s produced invalid check results: %w", definition.ID, err)
	}
	return output, nil
}

func runCaseProcess(ctx context.Context, item testkit.Case, environment testkit.CaseContext, contextPath, logPath string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	caseContext, cancel := context.WithTimeout(ctx, time.Duration(item.Definition.TimeoutSeconds)*time.Second)
	defer cancel()
	command := exec.CommandContext(caseContext, executable, "case", "--id", item.Definition.ID, "--context-file", contextPath)
	command.Env = append(filteredEnvironment(os.Environ()),
		"TEST_RUN_ID="+environment.RunID,
		"TEST_SCENARIO="+environment.ScenarioID,
		"TEST_CASE_ID="+environment.CaseID,
		"TEST_NAMESPACE="+environment.Namespace,
		"TEST_RELEASE="+environment.Release,
		"TEST_CONTEXT_FILE="+contextPath,
		"TEST_CASE_OUTPUT_DIR="+environment.OutputDir,
	)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	command.Stdout = io.MultiWriter(logFile, os.Stdout)
	command.Stderr = io.MultiWriter(logFile, os.Stderr)
	err = command.Run()
	closeErr := logFile.Close()
	if err != nil {
		if cause := caseContext.Err(); cause != nil {
			return cause
		}
		return err
	}
	return closeErr
}

func (runtime *Runtime) cleanup(ctx context.Context, id, stateDir string, registration environment.Registration, registrationUID string, report *testkit.RunRecord) error {
	report.State = "cleaning"
	if err := saveRecord(stateDir, *report); err != nil {
		return err
	}
	registration.State = "cleaning"
	if err := runtime.Environment.UpdateRegistration(ctx, registration); err != nil {
		return err
	}
	pvcs, generated, err := runtime.Environment.OwnedResources(ctx, registration.ID, registration.Release, registration.Fullname)
	if err != nil {
		return err
	}
	report.Resources = append(report.Resources, pvcs...)
	report.Resources = append(report.Resources, generated...)
	if err := saveRecord(stateDir, *report); err != nil {
		return err
	}
	removed, err := runtime.Environment.Destroy(ctx, registration, registrationUID)
	if err != nil {
		return err
	}
	report.Resources = removed
	return nil
}

func (runtime *Runtime) startLease(parent context.Context, id, owner string) (context.Context, <-chan error, func()) {
	ctx, cancel := context.WithCancel(parent)
	errorsChannel := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewContext, renewCancel := context.WithTimeout(ctx, environment.RunnerLeaseDuration/3)
				err := runtime.Environment.RenewLease(renewContext, id, owner)
				renewCancel()
				if err != nil {
					errorsChannel <- fmt.Errorf("test ID lease renewal failed: %w", err)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, errorsChannel, func() {
		cancel()
		<-done
	}
}

func checkLease(ctx context.Context, leaseErrors <-chan error) error {
	select {
	case err := <-leaseErrors:
		return err
	default:
		return ctx.Err()
	}
}

func stateForError(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	return "failed"
}
