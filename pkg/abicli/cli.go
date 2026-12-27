package abicli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

var errUsage = errors.New("invalid arguments (see abi-cli --help)")

func Run(ctx context.Context, args []string, log io.Writer) error {
	return run(ctx, args, log, nil)
}

func run(ctx context.Context, args []string, log io.Writer, gh *github.Client) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(log, "Usage: abi-cli <init|submit|finalize|gitlab|run> [options]")
		fmt.Fprintln(log, "       abi-cli run --issue NUMBER [--project-id GITLAB_PROJECT_ID] [--auto-merge]")
		fmt.Fprintln(log, "       run uses GITHUB_REPOSITORY and GITHUB_RUN_ID or CI_PROJECT_ID and CI_PIPELINE_ID")
		return nil
	}
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "run":
		return runIssue(ctx, args[1:], log)
	case "gitlab":
		return dispatchGitLab(ctx, args[1:], log)
	case "init":
		return initialize(ctx, args[1:], log, gh)
	case "submit":
		return submit(ctx, args[1:], log)
	case "finalize":
		return finalize(ctx, args[1:], log)
	default:
		return errUsage
	}
}

func runIssue(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli run", flag.ContinueOnError)
	flags.SetOutput(log)
	var request common.RunRequest
	flags.IntVar(&request.Issue, "issue", 0, "number of an issue with abi-keep-open: true")
	flags.BoolVar(&request.AutoMerge, "auto-merge", false, "open a ready PR or MR and request provider auto-merge for this run")
	project := flags.String("project-id", os.Getenv("CI_PROJECT_ID"), "GitLab tracker project ID (defaults to CI_PROJECT_ID)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || request.Issue <= 0 {
		return errUsage
	}
	request.Repository = os.Getenv("GITHUB_REPOSITORY")
	runID := os.Getenv("GITHUB_RUN_ID")
	var err error
	if *project != "" {
		request.ProjectID, err = strconv.ParseInt(*project, 10, 64)
		if err != nil || request.ProjectID <= 0 || request.Repository != "" {
			return errUsage
		}
		runID = os.Getenv("CI_PIPELINE_ID")
	} else {
		if !common.ValidateGitHubRepository(request.Repository) {
			return errUsage
		}
		request.Submodules, err = submodulesFromEnv()
		if err != nil {
			return err
		}
	}
	request.RunID, err = strconv.ParseInt(runID, 10, 64)
	if err != nil || request.RunID <= 0 {
		return errUsage
	}
	client, err := newAPI(log)
	if err != nil {
		return err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return client.submitWithRetry(ctx, common.EndpointTasksRun, body, "")
}

func finalize(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli finalize", flag.ContinueOnError)
	flags.SetOutput(log)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errUsage
	}
	payload, err := readEvent()
	if err != nil {
		return err
	}
	target, reason, err := payload.closure(os.Getenv("GITHUB_EVENT_NAME"))
	if err != nil {
		return err
	}
	client, err := newAPI(log)
	if err != nil {
		return err
	}
	return client.finalize(ctx, target, reason)
}
