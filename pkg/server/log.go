package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func (s *Service) setTargetLogAttrs(fields *common.LogFields, repository, kind string, number int64) {
	if repository == "" || number <= 0 {
		return
	}
	fields.Provider = s.cfg.providerName()
	ref := fmt.Sprintf("%s#%d", strings.ToLower(repository), number)
	switch kind {
	case targetIssue:
		fields.Issue = ref
	case targetPull:
		fields.PullRequest = ref
	}
}

func (s *Service) setTaskLogAttrs(ctx context.Context, id, originRepository, originType string, originNumber int64,
	sourceRepository string, pullNumber sql.NullInt64) {
	fields := common.LogAttrs(ctx)
	fields.TaskID = id
	s.setTargetLogAttrs(fields, originRepository, originType, originNumber)
	if pullNumber.Valid {
		s.setTargetLogAttrs(fields, sourceRepository, targetPull, pullNumber.Int64)
	}
}

func (s *Service) setStoredTaskLogAttrs(ctx context.Context, task db.Task) {
	s.setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
}

// GitHub errors include response bodies and request URLs. Keep only the diagnostic metadata.
func (s *Service) logError(ctx context.Context, message string, err error, attrs ...any) {
	var response *http.Response
	var api *github.ErrorResponse
	var rate *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	var redirect *github.RedirectionError
	var auth *github.TwoFactorAuthError
	var transport *url.Error
	var path *os.PathError
	var cause string
	switch {
	case errors.As(err, &api):
		response, cause = api.Response, "GitHub API request failed"
	case errors.As(err, &rate):
		response, cause = rate.Response, "GitHub rate limit exceeded"
	case errors.As(err, &abuse):
		response, cause = abuse.Response, "GitHub secondary rate limit exceeded"
	case errors.As(err, &redirect):
		response, cause = redirect.Response, "GitHub redirected the request"
	case errors.As(err, &auth):
		response, cause = auth.Response, "GitHub authentication failed"
	case errors.As(err, &transport):
		switch {
		case errors.Is(err, context.Canceled):
			cause = context.Canceled.Error()
		case transport.Timeout():
			cause = "HTTP request timed out"
		default:
			cause = fmt.Sprintf("HTTP transport failed (%T)", transport.Err)
		}
	case errors.As(err, &path):
		cause = path.Op + ": " + path.Err.Error()
	default:
		cause = err.Error()
	}
	logFailure(s.logger, ctx, message, cause, response, attrs...)
}

func logFailure(logger *slog.Logger, ctx context.Context, message, cause string, response *http.Response, attrs ...any) {
	if response != nil {
		attrs = append(attrs, "github_status", response.StatusCode)
		if id := response.Header.Get("X-GitHub-Request-Id"); id != "" {
			attrs = append(attrs, "github_request_id", id)
		}
	}
	logger.ErrorContext(ctx, message, append(attrs, "error", cause)...)
}
