package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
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

func (g *gitLabHost) currentUserID(ctx context.Context) (int64, error) {
	if id := g.tokenOwnerID.Load(); id != 0 {
		return id, nil
	}
	user, err := gitLabResult(g.client.Users.CurrentUser(gitlab.WithContext(ctx)))
	if err != nil {
		return 0, err
	}
	if user.ID <= 0 {
		return 0, errGitLab
	}
	g.tokenOwnerID.Store(user.ID)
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
		hiddenGitLabNote(&n.Note) {
		return commentInfo{}, errNotFound
	}
	needsReviewCheck := !gitLabOriginal(n.CreatedAt, n.UpdatedAt)
	if needsReviewCheck && !n.canBeReviewSummary(t) {
		return commentInfo{}, reject(errNotFound, "GitLab comment timestamps are missing or differ; post a new comment")
	}
	if n.Author.Bot {
		return commentInfo{}, errAutomatedEvent
	}
	if n.Author.ID <= 0 {
		return commentInfo{}, errNotAllowed
	}
	if needsReviewCheck {
		if err := g.verifyReviewSummary(ctx, &n); err != nil {
			return commentInfo{}, err
		}
	}
	return commentInfo{
		authorID: n.Author.ID,
		author:   n.Author.Username,
		body:     n.Body,
		at:       *n.CreatedAt,
		inline:   n.Type == gitlab.DiffNote || n.Position != nil,
	}, nil
}

func (n *gitLabNote) canBeReviewSummary(t common.Target) bool {
	return t.Type == targetPull && n.Position == nil && (n.Type == "" || n.Type == gitlab.GenericNote) &&
		n.CreatedAt != nil && !n.CreatedAt.IsZero() && n.UpdatedAt != nil && n.UpdatedAt.After(*n.CreatedAt)
}

var errGitLabReviewUnverified = reject(errGitLab, "could not verify the GitLab review summary; check GraphQL access and GitLab 19.7+ reviewId support")

type gitLabReviewNote struct {
	ID, ReviewID string
	Body         *string
	Author       struct{ ID string }
	LastEditedBy json.RawMessage
}

func (g *gitLabHost) reviewNote(ctx context.Context, noteID int64) (gitLabReviewNote, error) {
	id := fmt.Sprintf("gid://gitlab/Note/%d", noteID)
	query := gitlab.GraphQLQuery{
		Query: `query($id: NoteID!) {
			note(id: $id) { id body reviewId author { id } lastEditedBy { id } }
		}`,
		Variables: map[string]any{"id": id},
	}
	var result struct {
		Errors []any
		Data   struct{ Note gitLabReviewNote }
	}
	if err := gitLabError(g.client.GraphQL.Do(query, &result, gitlab.WithContext(ctx))); err != nil {
		return gitLabReviewNote{}, reject(err, "verify GitLab review summary via GraphQL: "+err.Error())
	}
	note := result.Data.Note
	if len(result.Errors) != 0 || note.ID != id || note.Body == nil {
		return gitLabReviewNote{}, errGitLabReviewUnverified
	}
	return note, nil
}

// GitLab backdates a summary to the review's creation time.
func (g *gitLabHost) verifyReviewSummary(ctx context.Context, rest *gitLabNote) error {
	// Reject disallowed authors before GraphQL. verifiedComment still checks the full profile.
	if err := g.cfg.authorize(rest.Author.Username); err != nil {
		return err
	}
	note, err := g.reviewNote(ctx, rest.ID)
	if err != nil {
		return err
	}
	if note.Author.ID != fmt.Sprintf("gid://gitlab/User/%d", rest.Author.ID) {
		return errGitLabReviewUnverified
	}
	if err := note.verifyUnedited(); err != nil {
		return err
	}
	if *note.Body != rest.Body {
		return reject(errConflict, "GitLab comment changed during verification; post a new top-level comment")
	}
	if !validGitLabGlobalID(note.ReviewID, "Review") {
		return reject(errConflict, "GitLab comment timestamps differ and no review summary could be verified; post a new top-level comment")
	}
	return nil
}

// lastEditedAt falls back to updated_at. Only an explicit null editor rules out edits.
func (n *gitLabReviewNote) verifyUnedited() error {
	if string(n.LastEditedBy) == "null" {
		return nil
	}
	var editor struct{ ID string }
	if json.Unmarshal(n.LastEditedBy, &editor) != nil || !validGitLabGlobalID(editor.ID, "User") {
		return errGitLabReviewUnverified
	}
	return reject(errConflict, "GitLab comment was edited; post a new top-level comment")
}

func validGitLabGlobalID(gid, model string) bool {
	raw, ok := strings.CutPrefix(gid, "gid://gitlab/"+model+"/")
	id, err := strconv.ParseInt(raw, 10, 64)
	return ok && err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

// GitLab executes quick actions in API-created notes under the token owner's identity.
var quickAction = regexp.MustCompile(`(?m)^([ \t]*)/`)

func gitLabPostedComment(note *gitlab.Note, fallback string) postedComment {
	comment := postedComment{
		id:   note.ID,
		body: cmp.Or(note.Body, fallback),
	}
	if note.CreatedAt != nil {
		comment.createdAt = *note.CreatedAt
	}
	return comment
}

func (g *gitLabHost) postComment(ctx context.Context, t common.Target, body string) (postedComment, error) {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return postedComment{}, err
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
		return postedComment{}, err
	}
	return gitLabPostedComment(note, body), nil
}

func (g *gitLabHost) findResultComment(ctx context.Context, t common.Target, marker string, started sql.NullInt64) (postedComment, error) {
	project, err := g.verifiedProject(ctx, t.Repository)
	if err != nil {
		return postedComment{}, err
	}
	authorID, err := g.currentUserID(ctx)
	if err != nil {
		return postedComment{}, err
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
			return postedComment{}, err
		}
		if note.Author.ID == authorID && !hiddenGitLabNote(note) && common.CommentMarker(note.Body) == marker {
			return gitLabPostedComment(note, ""), nil
		}
		if started.Valid && note.CreatedAt != nil && !note.CreatedAt.IsZero() && note.CreatedAt.Unix() < started.Int64-60 {
			break
		}
	}
	return postedComment{}, nil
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
	owner, err := g.currentUserID(ctx)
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
