package abicli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func pullContext(ctx context.Context, gh *github.Client, t trigger, pull *github.PullRequest, log io.Writer) (string, error) {
	owner, repo, _ := strings.Cut(t.target.Repository, "/")
	number := t.target.Number
	reviews, err := recentContext("list reviews", func(options *github.ListOptions) ([]*github.PullRequestReview, *github.Response, error) {
		return gh.PullRequests.ListReviews(ctx, owner, repo, number, options)
	}, t.reviewEntry)
	if err != nil {
		return "", err
	}
	currentInline, otherInline, err := inlineContext(ctx, gh, t)
	if err != nil {
		return "", err
	}
	files, reply, err := gh.PullRequests.ListFiles(ctx, owner, repo, number, &github.ListOptions{
		PerPage: 100,
	})
	if err != nil {
		return "", githubError("list changed files", reply)
	}
	discussion, err := discussionContext(ctx, gh, t)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(log, "Collected %d discussion comments, %d reviews, %d inline comments and %d changed files\n",
		len(discussion), len(reviews), len(currentInline)+len(otherInline), len(files))
	var text strings.Builder
	writeHeader(&text, "Pull request", t.target, pull.GetTitle(), pull.GetHTMLURL(), pull.GetUser(), pull.Labels)
	description := clipText(mention.ContextText(mention.Clip(pull.GetBody()), t.bot, false), fieldLimit)
	fmt.Fprintf(&text, "Base: %s\nHead: %s\n\nDescription:\n%s\n", contextField(pull.GetBase().GetRef()),
		contextField(pull.GetHead().GetRef()), description)
	writeSection(&text, "Inline comments on this review", currentInline, 6<<10)
	writeSection(&text, "Discussion", discussion, fieldLimit)
	writeSection(&text, "Previous reviews", reviews, fieldLimit)
	writeSection(&text, "Other inline comments", otherInline, fieldLimit)
	if len(files) > 0 {
		var changed strings.Builder
		for _, file := range files {
			fmt.Fprintf(&changed, "%s: %s\n", contextField(file.GetStatus()), contextField(file.GetFilename()))
		}
		fmt.Fprintf(&text, "\nChanged files:\n%s", clipText(changed.String(), fieldLimit))
	}
	return strings.TrimSpace(clipText(text.String(), common.MaxContextBytes)), nil
}

func (t trigger) reviewEntry(review *github.PullRequestReview) string {
	at := review.GetSubmittedAt().Time
	body := t.contextBody(pullReviewEvent, review.GetID(), at, review.GetBody())
	if body == "" {
		return ""
	}
	body = fmt.Sprintf("Review state: %s\n%s", contextField(review.GetState()), body)
	return contextEntry(review.GetUser(), at, body)
}

func inlineContext(ctx context.Context, gh *github.Client, t trigger) (current, other []string, err error) {
	owner, repo, _ := strings.Cut(t.target.Repository, "/")
	number := t.target.Number
	var reviewID int64
	if t.event.Type == pullReviewEvent {
		reviewID, err = strconv.ParseInt(t.event.ID, 10, 64)
		if err != nil {
			return nil, nil, errInvalidEvent
		}
		current, err = recentContext("list trigger's inline comments", func(options *github.ListOptions) ([]*github.PullRequestComment, *github.Response, error) {
			return gh.PullRequests.ListReviewComments(ctx, owner, repo, number, reviewID, options)
		}, t.inlineEntry)
		if err != nil {
			return nil, nil, err
		}
	}
	other, err = recentContext("list inline comments", func(options *github.ListOptions) ([]*github.PullRequestComment, *github.Response, error) {
		return gh.PullRequests.ListComments(ctx, owner, repo, number, &github.PullRequestListCommentsOptions{
			ListOptions: *options,
		})
	}, func(comment *github.PullRequestComment) string {
		if reviewID != 0 && comment.GetPullRequestReviewID() == reviewID {
			return ""
		}
		if !t.at.IsZero() && comment.GetCreatedAt().After(t.at) {
			return ""
		}
		return t.inlineEntry(comment)
	})
	return current, other, err
}

func (t trigger) inlineEntry(comment *github.PullRequestComment) string {
	body := t.commentBody(comment.GetBody())
	if body == "" {
		return ""
	}
	location := contextField(comment.GetPath())
	line := comment.GetLine()
	if line == 0 {
		line = comment.GetOriginalLine()
	}
	if line > 0 {
		location += ":" + strconv.Itoa(line)
	}
	return location + " - " + contextEntry(comment.GetUser(), comment.GetCreatedAt().Time, body)
}

func writeSection(text *strings.Builder, heading string, entries []string, limit int) {
	if len(entries) == 0 {
		return
	}
	fmt.Fprintf(text, "\n%s:\n%s", heading, clipText(strings.Join(entries, ""), limit))
}
