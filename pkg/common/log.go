package common

import (
	"context"
	"io"
	"log/slog"
)

const (
	LogRequestID       = "request_id"
	LogTaskID          = "task_id"
	LogExecutionID     = "execution_id"
	LogProvider        = "provider"
	LogIssue           = "issue"
	LogPullRequest     = "pull_request"
	LogGitHubIssue     = "github_issue"
	LogGitHubPR        = "github_pr"
	LogRoute           = "route"
	LogStatus          = "status"
	LogOperation       = "operation"
	LogExecutionStatus = "execution_status"
)

type logFieldsKey struct{}

type LogFields struct {
	RequestID   string
	Route       string
	Operation   string
	TaskID      string
	ExecutionID string
	Provider    string
	Issue       string
	PullRequest string
}

// Each request, worker or batch item owns a copy, including IDs discovered after it starts.
func WithLogScope(ctx context.Context) context.Context {
	fields := *LogAttrs(ctx)
	return context.WithValue(ctx, logFieldsKey{}, &fields)
}

func LogAttrs(ctx context.Context) *LogFields {
	if fields, ok := ctx.Value(logFieldsKey{}).(*LogFields); ok {
		return fields
	}
	return &LogFields{}
}

type contextHandler struct {
	slog.Handler
}

func (h contextHandler) Handle(ctx context.Context, record slog.Record) error {
	fields := LogAttrs(ctx)
	add := func(key, value string) {
		if value != "" {
			record.AddAttrs(slog.String(key, value))
		}
	}
	if fields.RequestID != "" {
		record.AddAttrs(slog.String(LogRequestID, fields.RequestID), slog.String(LogRoute, fields.Route))
	}
	add(LogOperation, fields.Operation)
	add(LogTaskID, fields.TaskID)
	add(LogExecutionID, fields.ExecutionID)
	add(LogProvider, fields.Provider)
	add(LogIssue, fields.Issue)
	add(LogPullRequest, fields.PullRequest)
	if fields.Provider == "github" {
		add(LogGitHubIssue, fields.Issue)
		add(LogGitHubPR, fields.PullRequest)
	}
	return h.Handler.Handle(ctx, record)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{Handler: h.Handler.WithGroup(name)}
}

func NewLogger(output io.Writer) *slog.Logger {
	return NewLoggerAtLevel(output, slog.LevelInfo)
}

func NewLoggerAtLevel(output io.Writer, level slog.Level) *slog.Logger {
	return slog.New(contextHandler{Handler: slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level})})
}
