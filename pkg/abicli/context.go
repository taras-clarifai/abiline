package abicli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

const (
	fieldLimit = 4 << 10
	maxPages   = 10
	maxEntries = 20
)

var errGitHubToken = errors.New("ABI_GH_TOKEN is required to collect GitHub context")

func issueContext(ctx context.Context, gh *github.Client, t trigger, issue *github.Issue, log io.Writer) (string, error) {
	var text strings.Builder
	writeHeader(&text, "Issue", t.target, issue.GetTitle(), issue.GetHTMLURL(), issue.GetUser(), issue.Labels)
	if t.event.Type == common.EventIssueOpened {
		return strings.TrimSpace(text.String()), nil
	}
	description := mention.ContextText(issue.GetBody(), t.bot, true)
	fmt.Fprintf(&text, "\nDescription:\n%s\n", clipText(description, fieldLimit))
	discussion, err := discussionContext(ctx, gh, t)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(log, "Collected %d discussion comments\n", len(discussion))
	text.WriteString("\nDiscussion:\n")
	text.WriteString(strings.Join(discussion, ""))
	return strings.TrimSpace(clipText(text.String(), common.MaxGitHubContextBytes)), nil
}

func writeHeader(text *strings.Builder, kind string, t common.Target, title, url string, author *github.User, labels []*github.Label) {
	fmt.Fprintf(text, "%s: %s#%d\nTitle: %s\nAuthor: %s\nURL: %s\n",
		kind, t.Repository, t.Number, contextField(title), contextField(author.GetLogin()), contextField(url))
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		names = append(names, contextField(label.GetName()))
	}
	fmt.Fprintf(text, "Labels: %s\n", clipText(strings.Join(names, ", "), fieldLimit))
}

func discussionContext(ctx context.Context, gh *github.Client, t trigger) ([]string, error) {
	owner, repo, _ := strings.Cut(t.target.Repository, "/")
	return recentContext("list discussion comments", func(options *github.ListOptions) ([]*github.IssueComment, *github.Response, error) {
		return gh.Issues.ListComments(ctx, owner, repo, t.target.Number, &github.IssueListCommentsOptions{
			ListOptions: *options,
		})
	}, func(comment *github.IssueComment) string {
		at := comment.GetCreatedAt().Time
		body := t.contextBody(issueCommentEvent, comment.GetID(), at, comment.GetBody())
		if body == "" {
			return ""
		}
		return contextEntry(comment.GetUser(), at, body)
	})
}

func (t trigger) contextBody(eventType string, id int64, at time.Time, body string) string {
	if t.event.Type == eventType && t.event.ID == strconv.FormatInt(id, 10) {
		return ""
	}
	if !t.at.IsZero() && at.After(t.at) {
		return ""
	}
	return t.commentBody(body)
}

func (t trigger) commentBody(body string) string {
	if strings.HasSuffix(strings.TrimSpace(body), common.StatusMarker) || mention.Control(body, t.bot) != "" {
		return ""
	}
	return clipText(mention.ContextText(body, t.bot, false), fieldLimit)
}

func recentContext[T any](operation string, list func(*github.ListOptions) ([]T, *github.Response, error), render func(T) string) ([]string, error) {
	options := &github.ListOptions{
		Page:    1,
		PerPage: 100,
	}
	first, reply, err := list(options)
	if err != nil {
		return nil, githubError(operation, reply)
	}
	if reply.LastPage > 1 {
		// GitHub returns these lists oldest first. Use the first request to locate the newest page.
		var entries []string
		options.Page = reply.LastPage
		for remaining := maxPages - 1; remaining > 0 && options.Page > 1; remaining-- {
			items, reply, err := list(options)
			if err != nil {
				return nil, githubError(operation, reply)
			}
			entries = appendNewest(entries, items, render)
			if len(entries) == maxEntries {
				return entries, nil
			}
			options.Page--
		}
		if options.Page == 1 {
			entries = appendNewest(entries, first, render)
		}
		return entries, nil
	}

	// Some responses only advertise a next page. Keep the newest entries within the request budget.
	entries := appendNewest(nil, first, render)
	for remaining := maxPages - 1; remaining > 0 && reply.NextPage > options.Page; remaining-- {
		options.Page = reply.NextPage
		var items []T
		items, reply, err = list(options)
		if err != nil {
			return nil, githubError(operation, reply)
		}
		entries = append(appendNewest(nil, items, render), entries...)
		entries = entries[:min(len(entries), maxEntries)]
	}
	return entries, nil
}

func appendNewest[T any](entries []string, items []T, render func(T) string) []string {
	for i := len(items) - 1; i >= 0 && len(entries) < maxEntries; i-- {
		if entry := render(items[i]); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func contextEntry(author *github.User, at time.Time, body string) string {
	return fmt.Sprintf("%s (%s):\n%s\n\n", contextField(author.GetLogin()), at.UTC().Format(time.RFC3339), body)
}

func contextField(text string) string {
	return clipText(mention.PlainText(text), fieldLimit)
}

func clipText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const marker = "\n[truncated]"
	end := limit - len(marker)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + marker
}

func githubError(operation string, reply *github.Response) error {
	if reply != nil {
		return fmt.Errorf("GitHub %s: HTTP %d", operation, reply.StatusCode)
	}
	return fmt.Errorf("GitHub %s: response unavailable", operation)
}
