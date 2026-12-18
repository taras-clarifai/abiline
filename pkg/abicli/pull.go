package abicli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

var errReviewRun = errors.New("review selector does not match the GitHub workflow run")

func getPull(ctx context.Context, gh *github.Client, t common.Target) (*github.PullRequest, error) {
	owner, repo, _ := strings.Cut(t.Repository, "/")
	pull, reply, err := gh.PullRequests.Get(ctx, owner, repo, t.Number)
	if err != nil {
		return nil, githubError("get pull request", reply)
	}
	if pull.GetNumber() != t.Number || !strings.EqualFold(pull.GetBase().GetRepo().GetFullName(), t.Repository) {
		return nil, errInvalidEvent
	}
	return pull, nil
}

func (t trigger) pullSkipReason(pull *github.PullRequest) string {
	switch {
	case pull.GetState() != "open":
		return common.SkipClosedPull
	case !strings.EqualFold(pull.GetHead().GetRepo().GetFullName(), t.target.Repository):
		return common.SkipFork
	case t.event.Type == pullReviewEvent && t.event.HeadSHA != pull.GetHead().GetSHA():
		return common.SkipStaleReview
	}
	return ""
}

func (e githubEvent) forwardedReview(ctx context.Context, gh *github.Client, number int, id int64, bot string) (trigger, *github.PullRequest, error) {
	t := common.Target{
		Repository: e.Repository.GetFullName(),
		Type:       targetPull,
		Number:     number,
	}
	if !validTarget(t) || id <= 0 || !e.validReviewRun() {
		return trigger{}, nil, errReviewRun
	}
	pull, err := getPull(ctx, gh, t)
	if err != nil {
		return trigger{}, nil, err
	}
	if !runMatchesPull(e.Run, pull) {
		return trigger{}, nil, errReviewRun
	}
	owner, repo, _ := strings.Cut(t.Repository, "/")
	review, reply, err := gh.PullRequests.GetReview(ctx, owner, repo, number, id)
	if err != nil {
		return trigger{}, nil, githubError("get submitted review", reply)
	}
	// The selector is untrusted. Match the live review to the run's author and creation time.
	separation := e.Run.GetCreatedAt().Sub(review.GetSubmittedAt().Time)
	if review.GetID() != id || review.GetUser().GetID() != e.Run.GetActor().GetID() ||
		separation < -30*time.Second || separation > 5*time.Minute {
		return trigger{}, nil, errReviewRun
	}
	tr, err := reviewTrigger(t.Repository, number, review, bot)
	return tr, pull, err
}

func (e githubEvent) validReviewRun() bool {
	run := e.Run
	return e.Action == "completed" && run.GetEvent() == pullReviewEvent && run.GetConclusion() == "success" &&
		e.Repository.GetID() > 0 && run.GetHeadRepository().GetID() == e.Repository.GetID() &&
		run.GetHeadBranch() != "" && run.GetActor().GetID() > 0 && !run.GetCreatedAt().IsZero()
}

func runMatchesPull(run *github.WorkflowRun, pull *github.PullRequest) bool {
	head := pull.GetHead()
	if head.GetRepo().GetID() != run.GetHeadRepository().GetID() || head.GetRef() != run.GetHeadBranch() {
		return false
	}
	linked := run.GetPullRequests()
	return len(linked) == 0 || slices.ContainsFunc(linked, func(pr *github.PullRequest) bool {
		return pr.GetNumber() == pull.GetNumber()
	})
}
