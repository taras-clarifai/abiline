package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func (s *Service) gitLabEvent(g *gitLabHost) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ref common.EventReference
		if err := decodeRequest(w, r, &ref); err != nil {
			s.respondError(w, r, err)
			return
		}
		if ref.ProjectID <= 0 || ref.Number <= 0 || ref.Target != targetIssue && ref.Target != targetPull {
			s.respondError(w, r, reject(errInvalidRequest, "invalid GitLab project or target"))
			return
		}
		ctx, repo, err := g.eventRepository(r.Context(), ref.ProjectID)
		if err != nil {
			s.respondError(w, r, err)
			return
		}
		t := common.Target{
			Repository: repo,
			Type:       ref.Target,
			Number:     ref.Number,
		}
		if ref.Event == "closed" && ref.ID == 0 && ref.SkipReason == "" {
			reason := issueClosed
			if t.Type == targetPull {
				reason = pullClosed
			}
			s.finalize(w, r.WithContext(ctx), common.FinalizeRequest{
				Target: t,
				Reason: reason,
			})
			return
		}
		e := common.TriggerEvent{
			Type: ref.Event,
			ID:   strconv.FormatInt(ref.ID, 10),
		}
		receipt, err := s.dispatchGitLab(ctx, g, t, e, ref.SkipReason)
		switch {
		case err != nil:
			s.respondError(w, r, err)
		case receipt.ExecutionID == "":
			w.WriteHeader(http.StatusNoContent)
		default:
			common.WriteJSON(w, http.StatusAccepted, receipt)
		}
	}
}

func (s *Service) dispatchGitLab(ctx context.Context, g *gitLabHost, t common.Target, e common.TriggerEvent, skipReason string) (common.ExecutionReceipt, error) {
	var empty common.ExecutionReceipt
	if err := s.validateTrigger(ctx, &t, e); err != nil {
		return empty, err
	}
	if skipReason != "" {
		if skipReason != common.SkipDispatch {
			return empty, reject(errInvalidRequest, "invalid GitLab dispatch failure")
		}
		if t.Type == targetIssue && e.Type == eventIssueComment {
			if _, err := s.issue(ctx, t.Repository, t.Number); err != nil {
				return empty, err
			}
		}
		return empty, s.skippedMention(ctx, t, e, verifiedControl{}, runnerSkipDetails[skipReason])
	}
	// A delivery retry can arrive after the discussion or the task has changed.
	prior, err := s.store.GetExecutionByEvent(ctx, eventKey(t, e))
	if err == nil {
		if prior.TargetType != t.Type || prior.TargetNumber != int64(t.Number) {
			return empty, errConflict
		}
		s.replayFeedback(ctx, t, e)
		return queuedReceipt(prior.TaskID, prior.ID), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}

	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return empty, err
	}
	ctx = context.WithValue(ctx, gitLabEventProjectKey{}, project)
	cmd, err := s.resolveGitLabCommand(ctx, g, t, e)
	var receipt common.ExecutionReceipt
	if err == nil && (cmd.control != "" || cmd.message != "") {
		receipt, err = s.runGitLabCommand(ctx, g, t, e, cmd)
		if err == nil {
			return receipt, nil
		}
	}
	if cmd.mentioned && !errors.Is(err, errAutomatedEvent) {
		detail := cmd.skipDetail
		if err != nil {
			detail = rejectionDetail(ctx, err)
		} else if detail == "" {
			detail = s.missingCommand()
		}
		s.acknowledgeSkipped(ctx, t, e, verifiedControl{
			body: cmd.body,
		}, detail)
	}
	return receipt, err
}

func (s *Service) runGitLabCommand(ctx context.Context, g *gitLabHost, t common.Target, e common.TriggerEvent, cmd gitLabCommand) (common.ExecutionReceipt, error) {
	var empty common.ExecutionReceipt
	if cmd.control != "" {
		return empty, s.applyControl(ctx, common.ControlRequest{
			Target:  t,
			Event:   e,
			Command: cmd.control,
			Message: cmd.message,
			Context: cmd.context,
		})
	}

	verified := verifiedControl{
		body:    cmd.body,
		initial: true,
	}
	if err := verified.applyExecutionDirectives(cmd.directives); err != nil {
		return empty, err
	}
	reservation := common.InitRequest{
		Target:     t,
		Event:      e,
		Submodules: g.cfg.GitLab.Submodules,
	}
	if t.Type == targetIssue {
		if err := cmd.directives.Apply(&reservation, common.IssueSource{}, s.cfg.validRepository); err != nil {
			return empty, reject(errInvalidRequest, err.Error())
		}
	} else if err := validatePull(t, cmd.pull); err != nil {
		return empty, err
	}
	task, err := s.reserveVerified(ctx, reservation, cmd.pull)
	if err != nil {
		return empty, err
	}
	request := common.SubmitRequest{
		TaskID:  task.TaskID,
		Target:  t,
		Event:   e,
		Message: cmd.message,
		Context: cmd.context,
	}
	if !*task.Created {
		return s.submit(ctx, request, &verifiedControl{})
	}
	// A new reservation already checked the target under its admission lock in this request.
	digest, err := s.submissionDigest(request)
	if err != nil {
		return empty, err
	}
	return s.queueVerified(ctx, request, digest, verified)
}

type gitLabCommand struct {
	control, message, context string
	body                      string
	mentioned                 bool
	skipDetail                string
	directives                mention.Directives
	pull                      *pullRequest
}

func (s *Service) resolveGitLabCommand(ctx context.Context, g *gitLabHost, t common.Target, e common.TriggerEvent) (gitLabCommand, error) {
	var cmd gitLabCommand
	var issue issueInfo
	var err error
	if t.Type == targetIssue {
		issue, err = s.issue(ctx, t.Repository, t.Number)
		if err != nil {
			return cmd, err
		}
	}
	title, body := issue.title, issue.body
	switch {
	case e.Type == common.EventIssueOpened && t.Type == targetIssue:
		cmd.message, cmd.directives, err = s.issueStart(ctx, issue, e)
		if err != nil {
			return cmd, err
		}
		cmd.mentioned = true
		cmd.body = issue.body
		body = ""
	case e.Type == eventIssueComment:
		comment, err := s.verifiedComment(ctx, t, e)
		if err != nil {
			return cmd, err
		}
		cmd.mentioned = mention.Contains(comment.body, s.cfg.ControlBot)
		if comment.inline {
			cmd.skipDetail = "Inline comments don't start work. Post the request in a top-level merge request comment."
			return cmd, nil
		}
		cmd.body = comment.body
		cmd.control, cmd.message, cmd.directives = mention.Parse(comment.body, s.cfg.ControlBot, t.Type == targetIssue)
		switch cmd.control {
		case common.ControlStatus, common.ControlStop, common.ControlFinish:
			return cmd, nil
		}
	}

	if t.Type == targetIssue {
		if issue.state != "open" {
			return cmd, reject(errConflict, "issue must be open")
		}
	} else {
		pull, err := g.getPull(ctx, t.Repository, t.Number)
		if err != nil {
			return cmd, err
		}
		if pull.state != "open" {
			return cmd, errPullNotOpen
		}
		cmd.pull = pull
		title, body = pull.title, pull.body
	}
	if cmd.message == "" {
		return cmd, nil
	}
	if len(cmd.message) > common.MaxMessageBytes {
		return cmd, reject(errInvalidRequest, "request exceeds the 8 KiB message limit")
	}
	cmd.context, err = g.taskContext(ctx, t, e, title, body)
	return cmd, err
}

func (g *gitLabHost) taskContext(ctx context.Context, t common.Target, e common.TriggerEvent, title, body string) (string, error) {
	var text strings.Builder
	fmt.Fprintf(&text, "%s/%s/-/%s\n%s\n%s\n", g.cfg.GitLab.URL, t.Repository, gitLabTargetPath(t),
		mention.PlainText(title), truncateComment(mention.PlainText(mention.Clip(body)), 8192))
	if e.Type == common.EventIssueOpened {
		return text.String(), nil
	}
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return "", err
	}
	if t.Type == targetPull {
		if err := g.writeChangedFiles(ctx, &text, project.ID, int64(t.Number)); err != nil {
			return "", err
		}
	}
	text.WriteString("\nDiscussion:\n")
	remaining := 4 * common.MaxContextBytes
	trigger, _ := strconv.ParseInt(e.ID, 10, 64)
	type discussion struct{ Notes []gitLabNote }
	path := fmt.Sprintf("projects/%d/%s/discussions", project.ID, gitLabTargetPath(t))
	discussions := func(page gitlab.ListOptions, opt gitlab.RequestOptionFunc) ([]*discussion, *gitlab.Response, error) {
		var threads []*discussion
		res, err := g.get(path, page, &threads, opt)
		return threads, res, err
	}
	for thread, err := range gitLabList(ctx, gitLabContext, discussions) {
		if err != nil {
			return "", err
		}
		if len(thread.Notes) == 0 || !thread.Notes[0].visibleInDiscussion() {
			continue
		}
		for i := range thread.Notes {
			note := &thread.Notes[i]
			if !note.eligibleForContext(trigger, remaining) {
				continue
			}
			// Count raw bytes even when normalization produces nothing.
			remaining -= len(note.Body)
			if mention.Control(note.Body, g.cfg.ControlBot) != "" {
				continue
			}
			body := mention.PlainText(note.Body)
			if body == "" {
				continue
			}
			note.writeContext(&text, body)
			if text.Len() >= common.MaxContextBytes {
				return truncateComment(text.String(), common.MaxContextBytes-16), nil
			}
		}
	}
	return text.String(), nil
}

func (g *gitLabHost) writeChangedFiles(ctx context.Context, text *strings.Builder, projectID, iid int64) error {
	text.WriteString("\nChanged files:\n")
	diffs := func(page gitlab.ListOptions, opt gitlab.RequestOptionFunc) ([]*gitlab.MergeRequestDiff, *gitlab.Response, error) {
		return g.client.MergeRequests.ListMergeRequestDiffs(projectID, iid, &gitlab.ListMergeRequestDiffsOptions{
			ListOptions: page,
		}, opt)
	}
	for file, err := range gitLabList(ctx, gitLabContext, diffs) {
		if err != nil {
			return err
		}
		fmt.Fprintln(text, file.NewPath)
		if text.Len() > 16<<10 {
			break
		}
	}
	return nil
}

func (n *gitLabNote) visibleInDiscussion() bool {
	return !n.Resolved && !hiddenGitLabNote(&n.Note)
}

func (n *gitLabNote) eligibleForContext(trigger int64, remaining int) bool {
	return n.visibleInDiscussion() && !n.Author.Bot && n.ID < trigger &&
		len(n.Body) <= min(mention.MaxInputBytes, remaining) && !common.IsGeneratedComment(n.Body)
}

func (n *gitLabNote) writeContext(text *strings.Builder, body string) {
	if pos := n.Position; pos != nil {
		path, line := pos.NewPath, pos.NewLine
		if line == 0 {
			path, line = pos.OldPath, pos.OldLine
		}
		fmt.Fprintf(text, "%s:%d ", path, line)
	}
	fmt.Fprintf(text, "%s: %s\n", n.Author.Username, truncateComment(body, 4096))
}
