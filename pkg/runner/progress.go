package runner

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

type agentProgress struct {
	logger    *slog.Logger
	mu        sync.Mutex
	lastAt    time.Time
	lastEvent string
	lastTool  string
	steps     int
	toolCalls int
}

func (w Workspace) startAgentProgress(ctx context.Context, session string) (*agentProgress, func()) {
	if w.Logger == nil || !w.Logger.Enabled(ctx, slog.LevelDebug) {
		return nil, func() {}
	}
	started := time.Now()
	progress := &agentProgress{
		logger:    w.Logger.With("session_id", session),
		lastAt:    started,
		lastEvent: "none",
		lastTool:  "none",
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { progress.heartbeat(ctx, started) })
	return progress, func() {
		cancel()
		workers.Wait()
	}
}

func (p *agentProgress) record(ctx context.Context, kind string, tool json.RawMessage, line []byte) {
	p.mu.Lock()
	p.lastAt = time.Now()
	switch kind {
	case "step_start":
		p.steps++
	case "tool_use":
		p.toolCalls++
		p.lastTool = knownTool(tool)
	case "step_finish", "text", "retry", "background_wait":
	default:
		kind = "other"
	}
	p.lastEvent = kind
	p.mu.Unlock()

	// Optional diagnostics must not make a valid session fail if the CLI changes their format.
	switch kind {
	case "retry":
		var retry struct {
			Attempt     int   `json:"attempt"`
			NextRetryAt int64 `json:"nextRetryAt"`
		}
		var attrs []any
		if json.Unmarshal(line, &retry) == nil {
			if retry.Attempt > 0 {
				attrs = append(attrs, "attempt", retry.Attempt)
			}
			if retry.NextRetryAt > 0 {
				attrs = append(attrs, "next_retry_at", time.UnixMilli(retry.NextRetryAt).UTC())
			}
		}
		p.logger.DebugContext(ctx, "OpenCode retry scheduled", attrs...)
	case "background_wait":
		var wait struct {
			Jobs []struct{} `json:"jobs"`
		}
		var attrs []any
		if json.Unmarshal(line, &wait) == nil && wait.Jobs != nil {
			attrs = append(attrs, "background_jobs", len(wait.Jobs))
		}
		p.logger.DebugContext(ctx, "OpenCode waiting for background jobs", attrs...)
	}
}

func knownTool(raw json.RawMessage) string {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		switch name {
		case "read", "glob", "grep", "edit", "write", "patch", "shell", "webfetch", "websearch",
			"question", "skill", "subagent", "execute", "generate_image":
			return name
		}
	}
	return "other"
}

func (p *agentProgress) heartbeat(ctx context.Context, started time.Time) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.mu.Lock()
			now := time.Now()
			event, tool, steps, calls, quiet := p.lastEvent, p.lastTool, p.steps, p.toolCalls, now.Sub(p.lastAt)
			p.mu.Unlock()
			p.logger.DebugContext(ctx, "OpenCode heartbeat",
				"elapsed_seconds", int64(now.Sub(started)/time.Second), "quiet_seconds", int64(quiet/time.Second),
				"steps", steps, "tool_calls", calls, "last_event", event, "last_tool", tool)
		}
	}
}
