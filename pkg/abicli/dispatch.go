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
	"gitlab.com/intmaker/abiline/pkg/mention"
)

const requestLimit = 256 << 10

var (
	taskIDPattern    = regexp.MustCompile(`^task_[a-zA-Z0-9_-]{1,100}$`)
	execIDPattern    = regexp.MustCompile(`^exec_[a-zA-Z0-9_-]{1,100}$`)
	errSubmodules    = errors.New("ABI_SUBMODULES must be true or false")
	errTaskTag       = errors.New("--tag or ABI_TASK_TAG must be a single valid task tag")
	errInvalidInit   = errors.New("server returned an invalid init receipt")
	errInvalidSubmit = errors.New("server returned an invalid submit receipt")
	errRequestSize   = errors.New("submission exceeds the server's 256 KiB request limit")
	errCommandSize   = errors.New("command exceeds 8 KiB")
)

type initOptions struct {
	statePath    string
	bot          string
	source       string
	base         string
	submodules   bool
	tag          string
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
	if err != nil || dispatch.event.ID == "" {
		return err
	}

	client, err := newAPI(log)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "Preparing %s %s for %s %s#%d (author=%q)\n", dispatch.event.Type, dispatch.event.ID,
		dispatch.target.Type, dispatch.target.Repository, dispatch.target.Number, dispatch.author.GetLogin())
	discussion, err := dispatch.prepareContext(ctx, event.Issue, log)
	if err != nil {
		dispatch.reportSkipped(ctx, log)
		return err
	}
	if dispatch.control != "" {
		return client.postJSON(ctx, common.EndpointTasksControl, common.ControlRequest{
			Target:  dispatch.target,
			Event:   dispatch.event,
			Command: dispatch.control,
			Message: dispatch.message,
			Context: discussion,
		}, http.StatusNoContent)
	}
	request := common.SubmitRequest{
		Target:  dispatch.target,
		Event:   dispatch.event,
		Message: dispatch.message,
		Context: discussion,
	}
	reservation, issueErr := dispatch.reservation(options)
	err = client.reserve(ctx, options.statePath, request, reservation)
	// With no source, the server can still resolve an existing issue task.
	var status responseError
	if issueErr != nil && errors.As(err, &status) && status.status == http.StatusBadRequest {
		return fmt.Errorf("%w: %w", issueErr, err)
	}
	return err
}

func parseInitOptions(args []string, log io.Writer) (initOptions, error) {
	var options initOptions
	flags := flag.NewFlagSet("abi-cli init", flag.ContinueOnError)
	flags.SetOutput(log)
	flags.StringVar(&options.statePath, "state", "", "private state file to create")
	flags.StringVar(&options.bot, "bot", mention.DefaultBot, "bot mention name without @")
	flags.StringVar(&options.source, "source", "", "initial issue source repository (overridden by an abi-repo: line)")
	flags.StringVar(&options.base, "base", "", "initial issue source base branch (defaults to the source repository's default branch)")
	options.tag = os.Getenv("ABI_TASK_TAG")
	tagSet := false
	flags.Func("tag", "task tag for server setup and cleanup (overridden by an abi-tag: line)", func(value string) error {
		if tagSet {
			return errTaskTag
		}
		options.tag, tagSet = value, true
		return nil
	})
	flags.IntVar(&options.reviewNumber, "review-number", 0, "PR number forwarded by a review workflow")
	flags.Int64Var(&options.reviewID, "review-id", 0, "review ID forwarded by a review workflow")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 || options.statePath == "" || !mention.ValidBot(options.bot) {
		return options, errUsage
	}
	if options.tag != "" && !common.ValidateTaskTag(options.tag) {
		return options, errTaskTag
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
	github *github.Client
	pull   *github.PullRequest
}

func (t trigger) reportSkipped(ctx context.Context, log io.Writer) {
	if !t.mentioned {
		return
	}
	client, err := newAPI(log)
	if err == nil {
		err = client.postJSON(ctx, common.EndpointTasksControl, common.ControlRequest{
			Target:  t.target,
			Event:   t.event,
			Command: common.ControlSkipped,
		}, http.StatusNoContent)
	}
	if err != nil {
		fmt.Fprintln(log, "Could not report skipped mention:", err)
	}
}

func (d resolvedDispatch) prepareContext(ctx context.Context, issue *github.Issue, log io.Writer) (string, error) {
	if d.message == "" {
		return "", nil
	}
	var discussion string
	var err error
	if d.pull == nil {
		discussion, err = issueContext(ctx, d.github, d.trigger, issue, log)
	} else {
		discussion, err = pullContext(ctx, d.github, d.trigger, d.pull, log)
	}
	if err != nil {
		return "", err
	}
	fmt.Fprintf(log, "Prepared %d bytes of context\n", len(discussion))
	return discussion, nil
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
	automated := resolved.fromAutomation()
	if automated || resolved.message == "" && resolved.control == "" {
		fmt.Fprintln(log, "Skipped: no actionable bot command")
		if !automated {
			resolved.reportSkipped(ctx, log)
		}
		return resolvedDispatch{}, nil
	}
	if len(resolved.message) > common.MaxMessageBytes {
		resolved.reportSkipped(ctx, log)
		return resolved, errCommandSize
	}
	if resolved.event.Type == common.EventIssueOpened || resolved.message == "" && resolved.event.Type == issueCommentEvent {
		return resolved, nil
	}
	resolved.github, err = githubClient(gh)
	if err != nil {
		resolved.reportSkipped(ctx, log)
		return resolved, err
	}
	if resolved.target.Type == targetIssue {
		return resolved, nil
	}
	if resolved.pull == nil {
		resolved.pull, err = getPull(ctx, resolved.github, resolved.target)
		if err != nil {
			resolved.reportSkipped(ctx, log)
			return resolved, err
		}
	}
	if !resolved.eligiblePull(resolved.pull) {
		fmt.Fprintln(log, "Skipped: PR is closed, from a fork, or the review is stale")
		resolved.reportSkipped(ctx, log)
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

func (d resolvedDispatch) reservation(options initOptions) (common.InitRequest, error) {
	request := common.InitRequest{
		Target:     d.target,
		Event:      d.event,
		Submodules: options.submodules,
		Tag:        options.tag,
	}
	if d.pull != nil {
		return request, nil
	}
	err := d.directives.Apply(&request, common.IssueSource{
		Repository: options.source,
		BaseBranch: options.base,
	}, common.ValidateGitHubRepository)
	return request, err
}

func (a *api) reserve(ctx context.Context, statePath string, request common.SubmitRequest, reservation common.InitRequest) error {
	body, err := json.Marshal(reservation)
	if err != nil {
		return err
	}
	state := dispatchState{
		Request: request,
	}
	if err := state.save(statePath); err != nil {
		return fmt.Errorf("create private state: %w", err)
	}
	response, err := a.post(ctx, common.EndpointTasksInit, body, http.StatusOK)
	if err != nil {
		return err
	}
	var receipt common.InitResponse
	if json.Unmarshal(response, &receipt) != nil || !taskIDPattern.MatchString(receipt.TaskID) || receipt.Created == nil {
		return errInvalidInit
	}
	if receipt.Tag != "" && !common.ValidateTaskTag(receipt.Tag) {
		return errInvalidInit
	}
	if *receipt.Created && receipt.Tag != reservation.Tag {
		return errInvalidInit
	}
	state.Request.TaskID = receipt.TaskID
	state.Tag = receipt.Tag
	if err := state.save(statePath); err != nil {
		return fmt.Errorf("save reservation for %s: %w", receipt.TaskID, err)
	}
	fmt.Fprintf(a.log, "Reserved task %s (created=%t)\n", receipt.TaskID, *receipt.Created)
	return state.writeOutputs()
}

func submit(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli submit", flag.ContinueOnError)
	flags.SetOutput(log)
	statePath := flags.String("state", "", "private state file created by init")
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
	body, err := json.Marshal(state.Request)
	if err != nil {
		return err
	}
	if len(body) > requestLimit {
		return errRequestSize
	}
	return client.queue(ctx, body, state.Request.TaskID)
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
