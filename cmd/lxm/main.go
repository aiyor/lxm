package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/remote"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

var logLevelVar = new(slog.LevelVar)

var (
	lastComputedPlan    *plan.Plan
	lastPlanDetails     *plan.SummaryDetails
	lastCommandWarnings []string
	lastApplyReport     *apply.ApplyReport
	lastCommandResults  []output.ResultItem
	lastImageResults    []output.ImageInfo
	lastOvsResults      []output.OVSResult
	lastRemoteList      map[string]output.RemoteInfo
	lastDefaultRemote   string
	lastRemoteCerts     []output.RemoteCertInfo
	lastDoctorChecks    []output.DoctorCheck
)

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit code %d", e.code)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runWithContext(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)
	cancel()
	os.Exit(code)
}

func run(args []string, stdout, stderr io.Writer, svc provider.Driver) int {
	return runWithContext(context.Background(), args, stdout, stderr, svc)
}

func runWithContext(ctx context.Context, args []string, stdout, stderr io.Writer, svc provider.Driver) int {
	logLevelVar.Set(slog.LevelInfo)
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: logLevelVar}))

	lastComputedPlan = nil
	lastPlanDetails = nil
	lastCommandWarnings = nil
	lastApplyReport = nil
	lastCommandResults = nil
	lastImageResults = nil
	lastOvsResults = nil
	lastRemoteList = nil
	lastDefaultRemote = ""
	lastRemoteCerts = nil
	lastDoctorChecks = nil

	var opts *cmdOptions

	getSvc := sync.OnceValues(func() (provider.Driver, error) {
		if svc != nil {
			return svc, nil
		}
		resOpts := remote.ResolveOptions{}
		if opts != nil {
			resOpts.Provider = provider.ProviderType(opts.provider)
			resOpts.RemoteName = opts.remote
			resOpts.TargetNode = opts.target
			resOpts.Project = opts.project
		}
		d, err := remote.ResolveDriver(resOpts)
		if err != nil {
			return nil, &exitError{code: 4, err: fmt.Errorf("failed to connect to provider: %w", err)}
		}
		return d, nil
	})

	rootCmd, opts := newRootCmd(ctx, stdout, stderr, getSvc, logger)
	rootCmd.SetArgs(args)
	rootCmd.SetOut(stdout)
	rootCmd.SetErr(stderr)

	err := rootCmd.ExecuteContext(ctx)

	executedCmd, _, _ := rootCmd.Find(args)
	cmdName := "lxm"
	target := ""

	if executedCmd != nil && executedCmd != rootCmd {
		cmdName = executedCmd.Name()
		parsedArgs := executedCmd.Flags().Args()
		if len(parsedArgs) > 0 {
			target = parsedArgs[0]
		}
	}

	exitCode := 0
	var finalErr error

	if ctx.Err() != nil {
		exitCode = 1
		finalErr = ctx.Err()
		fmt.Fprintf(stderr, "Error: operation interrupted: %v\n", ctx.Err())
	} else if err != nil {
		if ee, ok := errors.AsType[*exitError](err); ok {
			exitCode = ee.code
			finalErr = ee.err
			if ee.err != nil {
				fmt.Fprintf(stderr, "Error: %v\n", ee.err)
			}
		} else {
			exitCode = 2
			finalErr = err
			fmt.Fprintf(stderr, "Error: %v\nRun 'lxm --help' for usage.\n", err)
		}
	}

	fmtLower := strings.ToLower(opts.format)
	if fmtLower != "" && fmtLower != "text" && fmtLower != "json" {
		if exitCode == 0 {
			exitCode = 2
			finalErr = fmt.Errorf("invalid format %q, expected text|json", opts.format)
			fmt.Fprintf(stderr, "Error: %v\n", finalErr)
		}
	}

	isJSONFormat := fmtLower == "json"
	if !isJSONFormat {
		for i, arg := range args {
			if arg == "--format=json" || (arg == "--format" && i+1 < len(args) && strings.ToLower(args[i+1]) == "json") {
				isJSONFormat = true
				break
			}
		}
	}

	isHelpOrCompletion := false
	if executedCmd == rootCmd && err == nil {
		isHelpOrCompletion = true
	} else if executedCmd != nil {
		cmdPath := executedCmd.CommandPath()
		cName := executedCmd.Name()
		if strings.Contains(cmdPath, "help") || strings.Contains(cmdPath, "completion") || cName == "help" || cName == "completion" || executedCmd.Flags().Changed("help") {
			isHelpOrCompletion = true
		}
	}

	if isJSONFormat && !isHelpOrCompletion {
		env := output.NewEnvelope(cmdName, target)

		if lastComputedPlan != nil {
			env.Plan = output.PlanSummary{
				Summary: map[string]int{
					"create":   lastComputedPlan.Summary.Create,
					"update":   lastComputedPlan.Summary.Update,
					"recreate": lastComputedPlan.Summary.Recreate,
					"delete":   lastComputedPlan.Summary.Delete,
					"start":    lastComputedPlan.Summary.Start,
					"stop":     lastComputedPlan.Summary.Stop,
					"noop":     lastComputedPlan.Summary.Noop,
				},
				Steps:   lastComputedPlan.Steps,
				SHA256:  lastComputedPlan.SHA256,
				Offline: lastComputedPlan.Offline,
				Force:   lastComputedPlan.Force,
			}
			if lastComputedPlan.Targeting != nil {
				env.Plan.Targeting = lastComputedPlan.Targeting
			}
			// summary_details is additive: emit it only when the plan has a
			// network or raw-OVS plane or recipe work to report, so
			// network-free recipe-free fleets keep their byte-identical
			// envelope (issue #47 D2, issue #48 R1).
			if lastPlanDetails != nil && (lastPlanDetails.Network != nil || lastPlanDetails.OVS != nil || lastPlanDetails.Routes != nil || lastPlanDetails.RecipesToRun > 0) {
				env.Plan.SummaryDetails = lastPlanDetails
			}
			// Optional collections are only emitted when non-empty, so a
			// no-network / no-OVS / no-check command produces a minimal
			// envelope instead of explicit nulls.
			if len(lastComputedPlan.NetworkSteps) > 0 {
				env.Plan.NetworkSteps = lastComputedPlan.NetworkSteps
			}
			if len(lastComputedPlan.OVSSteps) > 0 {
				env.Plan.OVSSteps = lastComputedPlan.OVSSteps
			}
			if len(lastComputedPlan.RouteSteps) > 0 {
				env.Plan.RouteSteps = lastComputedPlan.RouteSteps
			}
			if len(lastComputedPlan.Checks) > 0 {
				env.Plan.Checks = lastComputedPlan.Checks
			}
		}

		if lastApplyReport != nil {
			for _, r := range lastApplyReport.Results {
				env.Results = append(env.Results, output.ResultItem{
					Container:       r.Container,
					Action:          r.Action,
					Changed:         r.Changed,
					OK:              r.OK,
					DurationMS:      r.DurationMS,
					RecipesRun:      r.RecipesRun,
					RecipesSkipped:  r.RecipesSkipped,
					PowerTransition: r.PowerTransition,
				})
			}
			for _, n := range lastApplyReport.NetworkResults {
				env.NetworkResults = append(env.NetworkResults, output.NetworkResult{
					Name:       n.Name,
					Kind:       n.Kind,
					Changed:    n.Changed,
					OK:         n.OK,
					DurationMS: n.DurationMS,
					Error:      n.Error,
				})
			}
			for _, r := range lastApplyReport.RouteResults {
				env.RouteResults = append(env.RouteResults, output.RouteResult{
					Kind:        r.Kind,
					Member:      r.Member,
					Destination: r.Destination,
					Changed:     r.Changed,
					OK:          r.OK,
					DurationMS:  r.DurationMS,
					Error:       r.Error,
				})
			}
		}

		if len(lastCommandResults) > 0 {
			env.Results = append(env.Results, lastCommandResults...)
		}
		env.Images = append(env.Images, lastImageResults...)
		env.OVSResults = append(env.OVSResults, lastOvsResults...)
		// Remote registry (issue #70): `remote list` used to encode the config
		// document directly to stdout before this envelope was emitted,
		// producing two concatenated JSON documents. The data now rides in the
		// envelope's additive remotes/default_remote fields instead.
		if len(lastRemoteList) > 0 {
			env.Remotes = lastRemoteList
			env.DefaultRemote = lastDefaultRemote
		}
		if len(lastRemoteCerts) > 0 {
			env.RemoteCertificates = lastRemoteCerts
		}
		if len(lastDoctorChecks) > 0 {
			env.Checks = lastDoctorChecks
		}

		if lastComputedPlan != nil && len(lastComputedPlan.Warnings) > 0 {
			env.Warnings = append(env.Warnings, lastComputedPlan.Warnings...)
		}
		if lastApplyReport != nil && len(lastApplyReport.Warnings) > 0 {
			env.Warnings = append(env.Warnings, lastApplyReport.Warnings...)
		}
		if len(lastCommandWarnings) > 0 {
			env.Warnings = append(env.Warnings, lastCommandWarnings...)
		}

		if exitCode != 0 {
			if ctx.Err() == nil && lastApplyReport != nil && len(lastApplyReport.Errors) > 0 {
				// Propagate the executor's structured errors (UG5 B1): the
				// per-container ErrorInfo list carries the code, container,
				// message, and the retryable flag computed by
				// ClassifyLXDError (e.g. ETag drift -> retryable: true).
				// Rebuilding from the single exit error here would drop the
				// container field and hardcode retryable: false, breaking
				// the documented "retryable on drift" contract. On an
				// interrupt (ctx.Err() != nil) the exit code is forced to 1
				// and the report's per-container codes would violate the
				// code-to-exit mapping, so that path keeps the single
				// INTERNAL_ERROR entry via SetExitCode.
				env.ExitCode = exitCode
				env.OK = false
				for _, rerr := range lastApplyReport.Errors {
					env.Errors = append(env.Errors, output.ErrorInfo{
						Code:      rerr.Code,
						Container: rerr.Container,
						Name:      rerr.Name,
						Message:   rerr.Message,
						Retryable: rerr.Retryable,
					})
				}
			} else {
				env.SetExitCode(exitCode, finalErr, "", false)
			}
		}
		_ = output.Emit(stdout, "json", env)
	}

	return exitCode
}
