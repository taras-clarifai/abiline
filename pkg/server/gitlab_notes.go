package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"gitlab.com/intmaker/abiline/pkg/common"
)

type gitLabNote struct {
	gitlab.Note
	Author gitlab.User `json:"author"`
}

func hiddenGitLabNote(n *gitlab.Note) bool {
	return n.System || n.Internal || n.Confidential
}

func (g *gitLabHost) userID(ctx context.Context) (int64, error) {
	if id := g.botID.Load(); id != 0 {
		return id, nil
	}
	user, err := gitLabResult(g.client.Users.CurrentUser(gitlab.WithContext(ctx)))
	if err != nil {
		return 0, err
	}
	if user.ID <= 0 {
		return 0, errGitLab
	}
	g.botID.Store(user.ID)
	return user.ID, nil
}

func (g *gitLabHost) comment(ctx context.Context, t common.Target, id int64) (commentInfo, error) {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return commentInfo{}, err
	}
	var n gitLabNote
	path := fmt.Sprintf("projects/%d/%s/notes/%d", project.ID, gitLabTargetPath(t), id)
	if err := gitLabError(g.get(path, nil, &n, gitlab.WithContext(ctx))); err != nil {
		return commentInfo{}, err
	}
	kind := "Issue"
	if t.Type == targetPull {
		kind = "MergeRequest"
	}
	if n.ID != id || n.NoteableType != kind || n.NoteableIID != int64(t.Number) || n.ProjectID != project.ID ||
		!gitLabOriginal(n.CreatedAt, n.UpdatedAt) || hiddenGitLabNote(&n.Note) {
		return commentInfo{}, errNotFound
	}
	bot, err := g.userID(ctx)
	if err != nil {
		return commentInfo{}, err
	}
	if n.Author.Bot || n.Author.ID <= 0 || n.Author.ID == bot {
		return commentInfo{}, errNotAllowed
	}
	return commentInfo{
		author: n.Author.Username,
		body:   n.Body,
		at:     *n.CreatedAt,
		inline: n.Type == gitlab.DiffNote || n.Position != nil,
	}, nil
}

// GitLab executes quick actions in API-created notes under the token owner's identity.
var quickAction = regexp.MustCompile(`(?m)^([ \t]*)/`)

func (g *gitLabHost) postComment(ctx context.Context, t common.Target, body string) (int64, error) {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return 0, err
	}
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	body = quickAction.ReplaceAllString(body, "${1}&#47;")
	var note *gitlab.Note
	if t.Type == targetPull {
		note, err = gitLabResult(g.client.Notes.CreateMergeRequestNote(project.ID, int64(t.Number), &gitlab.CreateMergeRequestNoteOptions{
			Body: &body,
		}, gitlab.WithContext(ctx)))
	} else {
		note, err = gitLabResult(g.client.Notes.CreateIssueNote(project.ID, int64(t.Number), &gitlab.CreateIssueNoteOptions{
			Body: &body,
		}, gitlab.WithContext(ctx)))
	}
	if err != nil {
		return 0, err
	}
	return note.ID, nil
}

func (g *gitLabHost) findResultComment(ctx context.Context, t common.Target, marker string, started sql.NullInt64) (int64, error) {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return 0, err
	}
	author, err := g.userID(ctx)
	if err != nil {
		return 0, err
	}
	fetch := func(page gitlab.ListOptions, opt gitlab.RequestOptionFunc) ([]*gitlab.Note, *gitlab.Response, error) {
		options := gitlab.ListIssueNotesOptions{
			ListOptions: page,
			OrderBy:     new("created_at"),
			Sort:        new("desc"),
		}
		if t.Type == targetPull {
			return g.client.Notes.ListMergeRequestNotes(project.ID, int64(t.Number), (*gitlab.ListMergeRequestNotesOptions)(&options), opt)
		}
		return g.client.Notes.ListIssueNotes(project.ID, int64(t.Number), &options, opt)
	}
	for note, err := range gitLabList(ctx, gitLabLookup, fetch) {
		if err != nil {
			return 0, err
		}
		if note.Author.ID == author && !hiddenGitLabNote(note) && strings.HasSuffix(strings.TrimSpace(note.Body), marker) {
			return note.ID, nil
		}
		if started.Valid && note.CreatedAt != nil && !note.CreatedAt.IsZero() && note.CreatedAt.Unix() < started.Int64-60 {
			break
		}
	}
	return 0, nil
}

// Label and reaction writes can succeed without a JSON response.
func gitLabFeedback(_ any, res *gitlab.Response, err error) error {
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return gitLabError(res, err)
}

func (*gitLabHost) feedbackAnchor(e common.TriggerEvent) string {
	return "#note_" + e.ID
}

func (g *gitLabHost) editFeedback(ctx context.Context, t common.Target, id int64, body string) error {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return err
	}
	opt := gitlab.WithContext(ctx)
	if t.Type == targetPull {
		return gitLabFeedback(g.client.Notes.UpdateMergeRequestNote(project.ID, int64(t.Number), id, &gitlab.UpdateMergeRequestNoteOptions{
			Body: &body,
		}, opt))
	}
	return gitLabFeedback(g.client.Notes.UpdateIssueNote(project.ID, int64(t.Number), id, &gitlab.UpdateIssueNoteOptions{
		Body: &body,
	}, opt))
}

func (g *gitLabHost) setSleeping(ctx context.Context, t common.Target, e common.TriggerEvent, sleeping bool) error {
	if sleeping {
		return g.award(ctx, t, e, "zzz")
	}
	// A successful award can return 204. Look up only the token owner's reaction.
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return err
	}
	owner, err := g.userID(ctx)
	if err != nil {
		return err
	}
	note, err := strconv.ParseInt(e.ID, 10, 64)
	if err != nil {
		return errInvalidRequest
	}
	api := g.client.AwardEmoji
	list, remove := api.ListIssuesAwardEmojiOnNote, api.DeleteIssuesAwardEmojiOnNote
	if t.Type == targetPull {
		list, remove = api.ListMergeRequestAwardEmojiOnNote, api.DeleteMergeRequestAwardEmojiOnNote
	}
	fetch := func(page gitlab.ListOptions, opt gitlab.RequestOptionFunc) ([]*gitlab.AwardEmoji, *gitlab.Response, error) {
		options := &gitlab.ListAwardEmojiOptions{
			ListOptions: page,
		}
		if e.Type == common.EventIssueOpened {
			return api.ListIssueAwardEmoji(project.ID, int64(t.Number), options, opt)
		}
		return list(project.ID, int64(t.Number), note, options, opt)
	}
	for award, err := range gitLabList(ctx, gitLabLookup, fetch) {
		if err != nil {
			return err
		}
		if award.Name == "zzz" && award.User.ID == owner && award.ID > 0 {
			if e.Type == common.EventIssueOpened {
				return gitLabError(api.DeleteIssueAwardEmoji(project.ID, int64(t.Number), award.ID, gitlab.WithContext(ctx)))
			}
			return gitLabError(remove(project.ID, int64(t.Number), note, award.ID, gitlab.WithContext(ctx)))
		}
	}
	return nil
}

func (g *gitLabHost) react(ctx context.Context, t common.Target, e common.TriggerEvent, _ string) error {
	return g.award(ctx, t, e, "eyes")
}

func (g *gitLabHost) award(ctx context.Context, t common.Target, e common.TriggerEvent, name string) error {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return err
	}
	emoji := &gitlab.CreateAwardEmojiOptions{
		Name: name,
	}
	opt := gitlab.WithContext(ctx)
	iid := int64(t.Number)
	if e.Type != eventIssueComment {
		if t.Type == targetPull {
			return gitLabFeedback(g.client.AwardEmoji.CreateMergeRequestAwardEmoji(project.ID, iid, emoji, opt))
		}
		return gitLabFeedback(g.client.AwardEmoji.CreateIssueAwardEmoji(project.ID, iid, emoji, opt))
	}
	id, err := strconv.ParseInt(e.ID, 10, 64)
	if err != nil {
		return errInvalidRequest
	}
	if t.Type == targetPull {
		return gitLabFeedback(g.client.AwardEmoji.CreateMergeRequestAwardEmojiOnNote(project.ID, iid, id, emoji, opt))
	}
	return gitLabFeedback(g.client.AwardEmoji.CreateIssuesAwardEmojiOnNote(project.ID, iid, id, emoji, opt))
}

func (g *gitLabHost) applyLabel(ctx context.Context, t common.Target, label string) error {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return err
	}
	var remove gitlab.LabelOptions
	for _, state := range progressStates {
		if other := g.cfg.Agent.Name + ": " + state; other != label {
			remove = append(remove, other)
		}
	}
	if t.Type == targetPull {
		return gitLabFeedback(g.client.MergeRequests.UpdateMergeRequest(project.ID, int64(t.Number), &gitlab.UpdateMergeRequestOptions{
			AddLabels:    &gitlab.LabelOptions{label},
			RemoveLabels: &remove,
		}, gitlab.WithContext(ctx)))
	}
	return gitLabFeedback(g.client.Issues.UpdateIssue(project.ID, int64(t.Number), &gitlab.UpdateIssueOptions{
		AddLabels:    &gitlab.LabelOptions{label},
		RemoveLabels: &remove,
	}, gitlab.WithContext(ctx)))
}
