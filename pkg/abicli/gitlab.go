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
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

var errGitLabPayload = errors.New("invalid GitLab webhook payload")

const noGitLabCommand = "no actionable GitLab event"

// TRIGGER_PAYLOAD lacks X-Gitlab-Event. Some client-go comment types also omit
// project.id, user.bot and the internal/confidential flags.
type gitLabEnvelope struct {
	Kind    gitlab.EventTargetTypeValue `json:"object_kind"`
	Project struct{ ID int64 }
	User    struct {
		Username string
		Bot      bool
	}
	Attributes struct {
		Target                         string `json:"noteable_type"`
		Type                           gitlab.NoteTypeValue
		Internal, System, Confidential bool
	} `json:"object_attributes"`
}

func (hook *gitLabEnvelope) eventType(bot string) (gitlab.EventType, string) {
	a := hook.Attributes
	if a.Internal || a.System || a.Confidential {
		return "", noGitLabCommand
	}
	switch hook.Kind {
	case gitlab.IssueEventTargetType:
		return gitlab.EventTypeIssue, ""
	case gitlab.MergeRequestEventTargetType:
		return gitlab.EventTypeMergeRequest, ""
	case gitlab.NoteEventTargetType:
		if hook.User.Bot || strings.EqualFold(botLogin(bot), hook.User.Username) {
			return "", "note from an automation account"
		}
		if (a.Target == "Issue" || a.Target == "MergeRequest") && a.Type != gitlab.DiffNote {
			return gitlab.EventTypeNote, ""
		}
	}
	return "", noGitLabCommand
}

func gitLabReference(data []byte, bot string) (common.EventReference, string, error) {
	var hook gitLabEnvelope
	var ref common.EventReference
	if json.Unmarshal(data, &hook) != nil || hook.Kind == "" {
		return ref, "", errGitLabPayload
	}
	kind, skip := hook.eventType(bot)
	if skip != "" {
		return ref, skip, nil
	}
	event, err := gitlab.ParseWebhook(kind, data)
	if err != nil {
		return ref, "", errGitLabPayload
	}
	ref.ProjectID = hook.Project.ID
	switch e := event.(type) {
	case *gitlab.IssueEvent:
		attr := e.ObjectAttributes
		ref.Target, ref.Number = targetIssue, int(attr.IID)
		switch attr.Action {
		case "open":
			if message, _ := mention.ParseIssueStart(attr.Description, attr.Title, bot); message != "" {
				ref.Event, ref.ID = common.EventIssueOpened, attr.ID
			}
		case "close":
			ref.Event = "closed"
		case "update":
			return ref, "issue update (only open and close are actionable)", nil
		}
	case *gitlab.MergeEvent:
		attr := e.ObjectAttributes
		if attr.Action == "close" || attr.Action == "merge" {
			ref.Target, ref.Number, ref.Event = targetPull, int(attr.IID), "closed"
		}
	case *gitlab.IssueCommentEvent:
		attr := e.ObjectAttributes
		if !e.Issue.Confidential && gitLabCommandNote(attr.Action, attr.Note, bot, true) {
			ref.Target, ref.Number, ref.Event, ref.ID = targetIssue, int(e.Issue.IID), issueCommentEvent, attr.ID
		}
	case *gitlab.MergeCommentEvent:
		attr := e.ObjectAttributes
		if gitLabCommandNote(attr.Action, attr.Note, bot, false) {
			ref.Target, ref.Number, ref.Event, ref.ID = targetPull, int(e.MergeRequest.IID), issueCommentEvent, attr.ID
		}
	}
	return ref, noGitLabCommand, nil
}

func gitLabCommandNote(action gitlab.CommentEventAction, note, bot string, issue bool) bool {
	if action != gitlab.CommentEventActionCreate {
		return false
	}
	text := strings.TrimSpace(note)
	last := text[strings.LastIndexByte(text, '\n')+1:]
	if last == common.StatusMarker || strings.HasPrefix(last, common.ExecutionMarkerPrefix) && strings.HasSuffix(last, " -->") {
		return false
	}
	control, message, _ := mention.Parse(note, bot, issue)
	return message != "" || control != "" && control != common.ControlRestart
}

func dispatchGitLab(ctx context.Context, args []string, log io.Writer) error {
	flags := flag.NewFlagSet("abi-cli gitlab", flag.ContinueOnError)
	flags.SetOutput(log)
	path := flags.String("event", os.Getenv("TRIGGER_PAYLOAD"), "GitLab trigger payload file")
	bot := flags.String("bot", mention.DefaultBot, "bot mention name without @")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *path == "" || !mention.ValidBot(*bot) {
		return errUsage
	}
	data, err := readLimited(*path, 2<<20)
	if err != nil {
		return err
	}
	ref, reason, err := gitLabReference(data, *bot)
	if err != nil {
		return err
	}
	if ref.Event == "" {
		fmt.Fprintln(log, "Skipped:", reason)
		return nil
	}
	if ref.ProjectID <= 0 || ref.Number <= 0 || ref.Event != "closed" && ref.ID <= 0 {
		return errGitLabPayload
	}
	client, err := newAPI(log)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "GitLab project=%d target=%s number=%d event=%s id=%d\n", ref.ProjectID, ref.Target, ref.Number, ref.Event, ref.ID)
	return client.postJSON(ctx, common.EndpointEvents, ref, http.StatusAccepted, http.StatusNoContent)
}
