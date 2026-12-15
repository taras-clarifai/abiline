package abicli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

const requestLimit = 256 << 10

var (
	botPattern        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)
	taskIDPattern     = regexp.MustCompile(`^task_[a-zA-Z0-9_-]{1,100}$`)
	execIDPattern     = regexp.MustCompile(`^exec_[a-zA-Z0-9_-]{1,100}$`)
	errIssueSource    = errors.New("issue source must be a GitHub owner/repo")
	errIssueDirective = errors.New("use a single repo: owner/repo line to select the issue source")
	errSubmodules     = errors.New("ABI_SUBMODULES must be true or false")
	errInvalidInit    = errors.New("server returned an invalid init receipt")
	errInvalidSubmit  = errors.New("server returned an invalid submit receipt")
	errSetupEnv       = errors.New("setup environment must be a JSON object of valid environment names and string values")
	errSetupScript    = errors.New("cleanup script contains a NUL byte")
	errRequestSize    = errors.New("submission exceeds the server's 256 KiB request limit")
	errCommandSize    = errors.New("command exceeds 8 KiB")
)

type initOptions struct {
	statePath    string
	bot          string
	source       string
	base         string
	submodules   bool
	reviewNumber int
	reviewID     int64
}

func initialize(ctx context.Context, args []string, log io.Writer, gh *github.Client) error {
	options, err := parseInitOptions(args, log)
	if err != nil {
		return err
	}
	event, err := readEvent()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	dispatch, err := resolveDispatch(ctx, event, options, gh, log)
	if err != nil || dispatch.message == "" {
		return err
	}

	client, err := newAPI(log)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "Preparing %s %s for %s %s#%d (author=%q)\n", dispatch.event.Type, dispatch.event.ID,
		dispatch.target.Type, dispatch.target.Repository, dispatch.target.Number, dispatch.author.GetLogin())
	request := common.SubmitRequest{
		Target:             dispatch.target,
		Event:              dispatch.event,
		Message:            dispatch.message,
		ProjectInstruction: strings.TrimSpace(os.Getenv("ABI_PROJECT_INSTRUCTION")),
	}
	if dispatch.pull == nil {
		request.Context, err = issueContext(ctx, dispatch.github, dispatch.trigger, event.Issue, log)
	} else {
		request.Context, err = pullContext(ctx, dispatch.github, dispatch.trigger, dispatch.pull, log)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "Prepared %d bytes of context\n", len(request.Context))
	err = client.reserve(ctx, options, request, dispatch.source)
	// With no source, the server can still resolve an existing issue task.
	var status responseError
	if dispatch.sourceErr != nil && errors.As(err, &status) && status.status == http.StatusBadRequest {
		return fmt.Errorf("%w: %w", dispatch.sourceErr, err)
	}
	return err
}

func parseInitOptions(args []string, log io.Writer) (initOptions, error) {
	var options initOptions
	flags := flag.NewFlagSet("abi-cli init", flag.ContinueOnError)
	flags.SetOutput(log)
	flags.StringVar(&options.statePath, "state", "", "private state file to create")
	flags.StringVar(&options.bot, "bot", "abi", "bot mention name without @")
	flags.StringVar(&options.source, "source", "", "initial issue source repository (overridden by a repo: line)")
	flags.StringVar(&options.base, "base", "", "initial issue source base branch (defaults to the source repository's default branch)")
	flags.IntVar(&options.reviewNumber, "review-number", 0, "PR number forwarded by a review workflow")
	flags.Int64Var(&options.reviewID, "review-id", 0, "review ID forwarded by a review workflow")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 || options.statePath == "" || !botPattern.MatchString(options.bot) {
		return options, errUsage
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ABI_SUBMODULES"))) {
	case "true":
		options.submodules = true
	case "", "false":
	default:
		return options, errSubmodules
	}
	return options, nil
}

type resolvedDispatch struct {
	trigger
	github    *github.Client
	source    *common.IssueSource
	sourceErr error
	pull      *github.PullRequest
}

func resolveDispatch(ctx context.Context, event githubEvent, options initOptions, gh *github.Client, log io.Writer) (resolvedDispatch, error) {
	var resolved resolvedDispatch
	var err error
	if name := os.Getenv("GITHUB_EVENT_NAME"); name == workflowRunEvent {
		gh, err = githubClient(gh)
		if err != nil {
			return resolved, err
		}
		resolved.trigger, resolved.pull, err = event.forwardedReview(ctx, gh, options.reviewNumber, options.reviewID, options.bot)
	} else {
		if options.reviewNumber != 0 || options.reviewID != 0 {
			return resolved, errUsage
		}
		resolved.trigger, err = event.trigger(name, options.bot)
	}
	if err != nil {
		return resolved, err
	}
	if resolved.ignored(options.bot) {
		fmt.Fprintln(log, "Skipped: no actionable bot command")
		return resolvedDispatch{}, nil
	}
	resolved.github, err = githubClient(gh)
	if err != nil {
		return resolved, err
	}
	if len(resolved.message) > 8<<10 {
		return resolved, errCommandSize
	}
	if resolved.target.Type == targetIssue {
		resolved.source, resolved.sourceErr = sourceForIssue(resolved.target.Repository, options, resolved.sourceDirectives)
		return resolved, nil
	}
	if resolved.pull == nil {
		resolved.pull, err = getPull(ctx, resolved.github, resolved.target)
		if err != nil {
			return resolved, err
		}
	}
	if !resolved.eligiblePull(resolved.pull) {
		fmt.Fprintln(log, "Skipped: PR is closed, from a fork, or the review is stale")
		return resolvedDispatch{}, nil
	}
	return resolved, nil
}

func githubClient(client *github.Client) (*github.Client, error) {
	if client != nil {
		return client, nil
	}
	token := os.Getenv("ABI_GH_TOKEN")
	if token == "" {
		return nil, errGitHubToken
	}
	return github.NewClient(github.WithTimeout(15*time.Second), github.WithAuthToken(token))
}

func sourceForIssue(targetRepository string, options initOptions, directives []string) (*common.IssueSource, error) {
	source := options.source
	if source == "" {
		source = targetRepository
	}
	if len(directives) != 0 {
		if len(directives) != 1 {
			return nil, errIssueDirective
		}
		source = directives[0]
	}
	if !common.ValidateGitHubRepository(source) {
		if len(directives) != 0 {
			return nil, errIssueDirective
		}
		return nil, errIssueSource
	}
	return &common.IssueSource{
		Repository: source,
		BaseBranch: options.base,
	}, nil
}

func (a *api) reserve(ctx context.Context, options initOptions, request common.SubmitRequest, source *common.IssueSource) error {
	body, err := json.Marshal(common.InitRequest{
		Target:         request.Target,
		NewIssueSource: source,
		Event:          request.Event,
		Submodules:     options.submodules,
	})
	if err != nil {
		return err
	}
	state := dispatchState{
		Request: request,
	}
	if err := state.save(options.statePath, true); err != nil {
		return fmt.Errorf("create private state: %w", err)
	}
	response, err := a.post(ctx, common.EndpointTasksInit, body, http.StatusOK)
	if err != nil {
		return err
	}
	var receipt common.InitResponse
	if json.Unmarshal(response, &receipt) != nil || !taskIDPattern.MatchString(receipt.TaskID) || receipt.SetupRequired == nil {
		return errInvalidInit
	}
	state.Request.TaskID = receipt.TaskID
	state.SetupRequired = *receipt.SetupRequired
	if err := state.save(options.statePath, false); err != nil {
		return fmt.Errorf("save reservation for %s: %w", receipt.TaskID, err)
	}
	fmt.Fprintf(a.log, "Reserved task %s (setup_required=%t)\n", receipt.TaskID, state.SetupRequired)
	return writeOutputs(receipt.TaskID, state.SetupRequired)
}

func submit(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli submit", flag.ContinueOnError)
	flags.SetOutput(log)
	statePath := flags.String("state", "", "private state file created by init")
	envPath := flags.String("env-file", "", "file containing a JSON map of setup environment variables")
	cleanupPath := flags.String("cleanup-file", "", "file containing the server-side cleanup script")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *statePath == "" {
		return errUsage
	}
	state, err := loadState(*statePath)
	if err != nil {
		return err
	}
	client, err := newAPI(log)
	if err != nil {
		return err
	}
	if !state.Prepared && state.SetupRequired {
		state.Request.Setup, err = readSetup(*envPath, *cleanupPath)
		if err != nil {
			return err
		}
	}
	body, err := json.Marshal(state.Request)
	if err != nil {
		return err
	}
	if len(body) > requestLimit {
		return errRequestSize
	}
	if !state.Prepared {
		state.Prepared = true
		if err := state.save(*statePath, false); err != nil {
			return fmt.Errorf("save submission for replay: %w", err)
		}
	}
	if setup := state.Request.Setup; setup != nil {
		fmt.Fprintf(log, "Prepared setup: %d environment variables, cleanup=%t\n", len(setup.Environment), setup.Cleanup != "")
	}
	return client.queue(ctx, body, state.Request.TaskID)
}

func readSetup(envPath, cleanupPath string) (*common.TaskSetup, error) {
	var setup common.TaskSetup
	if envPath != "" {
		data, err := readLimited(envPath, requestLimit)
		if err != nil {
			return nil, fmt.Errorf("read setup environment: %w", err)
		}
		var variables map[string]*string
		if json.Unmarshal(data, &variables) != nil || variables == nil {
			return nil, errSetupEnv
		}
		setup.Environment = make(map[string]string, len(variables))
		for name, value := range variables {
			if value == nil || !common.ValidateEnvironmentName(name) || len(*value) > 32<<10 || strings.ContainsRune(*value, 0) {
				return nil, errSetupEnv
			}
			setup.Environment[name] = *value
		}
	}
	if cleanupPath != "" {
		data, err := readLimited(cleanupPath, requestLimit)
		if err != nil {
			return nil, fmt.Errorf("read cleanup script: %w", err)
		}
		setup.Cleanup = string(data)
		if strings.ContainsRune(setup.Cleanup, 0) {
			return nil, errSetupScript
		}
	}
	if len(setup.Environment) == 0 && setup.Cleanup == "" {
		return nil, nil
	}
	return &setup, nil
}

func (a *api) queue(ctx context.Context, body []byte, taskID string) error {
	err := a.sendSubmission(ctx, body, taskID)
	var status responseError
	if errors.Is(err, errTransport) || errors.Is(err, errInvalidSubmit) ||
		errors.As(err, &status) && status.status >= 500 {
		fmt.Fprintln(a.log, "Submission receipt uncertain; replaying the saved request once")
		err = a.sendSubmission(ctx, body, taskID)
	}
	if err != nil {
		return fmt.Errorf("submit %s: %w (the prepared payload is saved in --state)", taskID, err)
	}
	return nil
}

func (a *api) sendSubmission(ctx context.Context, body []byte, taskID string) error {
	response, err := a.post(ctx, common.EndpointTasks, body, http.StatusAccepted)
	if err != nil {
		return err
	}
	var receipt common.ExecutionReceipt
	if json.Unmarshal(response, &receipt) != nil || receipt.TaskID != taskID ||
		!execIDPattern.MatchString(receipt.ExecutionID) || receipt.Status != "queued" {
		return errInvalidSubmit
	}
	fmt.Fprintf(a.log, "Task %s: execution %s is %s\n", receipt.TaskID, receipt.ExecutionID, receipt.Status)
	return nil
}
