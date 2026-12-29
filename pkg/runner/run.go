package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"gitlab.com/intmaker/abiline/pkg/common"
)

const TaskIDArgument = "{task_id}"

var (
	ErrAgentFailed    = errors.New("OpenCode execution failed")
	ErrAgentAuth      = errors.New("OpenCode provider authentication failed. Ask the server operator to check this task's provider credentials before retrying.")
	ErrAgentLimit     = errors.New("OpenCode provider free usage limit reached")
	ErrAgentSession   = errors.New("OpenCode returned an invalid session stream")
	errSessionCheck   = errors.New("could not verify OpenCode session in the task workspace")
	errMissingCommand = errors.New("no command configured")
)

// ResolveCommand validates argv and makes its executable absolute before changing to a task directory.
func ResolveCommand(argv []string) bool {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return false
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return false
		}
	}
	path, err := exec.LookPath(argv[0])
	if err != nil || !filepath.IsAbs(path) {
		return false
	}
	argv[0] = path
	return true
}

func command(ctx context.Context, dir string, variables map[string]string, prefix []string, args ...string) (*exec.Cmd, error) {
	if len(prefix) == 0 {
		return nil, errMissingCommand
	}
	environment, err := processEnvironment(variables)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, prefix[0], slices.Concat(prefix[1:], args)...)
	cmd.Dir = dir
	cmd.Env = environment
	return cmd, nil
}

func (w Workspace) command(ctx context.Context, variables map[string]string, prefix []string, args ...string) (*exec.Cmd, error) {
	if slices.Contains(prefix, TaskIDArgument) {
		if !common.ValidateTaskID(w.TaskID) || prefix[0] == TaskIDArgument {
			return nil, ErrWorkspaceIdentity
		}
		prefix = slices.Clone(prefix)
		for i, arg := range prefix {
			if arg == TaskIDArgument {
				prefix[i] = w.TaskID
			}
		}
	}
	return command(ctx, w.Path, variables, prefix, args...)
}

func (w Workspace) OpenCodeSession(ctx context.Context, prefix []string, session string) (*exec.Cmd, error) {
	path, err := filepath.EvalSymlinks(w.Path)
	if err != nil || path != w.Path {
		return nil, ErrWorkspaceIdentity
	}
	env := map[string]string{"ABILINE_RESUME_ONLY": "1"}
	if err := w.verifyOpenCodeSession(ctx, env, prefix, session); err != nil {
		return nil, err
	}
	cmd, err := w.command(ctx, env, prefix, "--standalone", "--session", session)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"TERM", "COLORTERM"} {
		if value := os.Getenv(key); value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd, nil
}

// --session would silently create a new conversation if the saved ID is missing.
func (w Workspace) verifyOpenCodeSession(ctx context.Context, env map[string]string, prefix []string, session string) error {
	probe, err := w.command(ctx, env, prefix, "api", "--standalone", "get", "/api/session/"+session)
	if err != nil {
		return err
	}
	output := boundedOutput{limit: 256 << 10}
	probe.Stdout = &output
	probe.Stderr = os.Stderr
	probe.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := RunWithWatchdog(probe); err != nil {
		return errors.Join(errSessionCheck, err)
	}
	var response struct {
		Data struct {
			ID       string
			Location struct{ Directory string }
		}
	}
	if output.truncated || json.Unmarshal(output.data, &response) != nil ||
		response.Data.ID != session || response.Data.Location.Directory != w.Path {
		return errSessionCheck
	}
	return nil
}

func (w Workspace) RunOpenCode(runCtx context.Context, prefix []string, model, session, prompt string, variables map[string]string) (string, error) {
	ctx, cancel := context.WithCancel(runCtx)
	defer cancel()
	args := []string{"run", "--standalone", "--session", session, "--format", "json"}
	if model != "" {
		args = append(args, "--model", model)
	}
	cmd, err := w.command(ctx, variables, prefix, args...)
	if err != nil {
		return "", err
	}
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Stderr = io.Discard
	superviseProcess(cmd)
	stdout, writer := io.Pipe()
	cmd.Stdout = writer
	exited := make(chan error, 1)
	go func() {
		err := RunWithWatchdog(cmd)
		writer.Close()
		exited <- err
	}()
	summary, streamErr := w.readAgentEvents(ctx, stdout, session)
	if streamErr != nil {
		cancel()
	}
	stdout.CloseWithError(streamErr)
	waitErr := <-exited
	w.debug(ctx, "OpenCode process exited", "exit_code", cmd.ProcessState.ExitCode())
	if err := verifyInactive(runCtx, cmd); err != nil {
		return "", err
	}
	if errors.Is(runCtx.Err(), context.Canceled) {
		return "", context.Canceled
	}
	if cmd.Process == nil || runCtx.Err() != nil {
		return "", ErrAgentFailed
	}
	if streamErr != nil {
		return "", streamErr
	}
	if waitErr != nil {
		return "", ErrAgentFailed
	}
	return summary, nil
}

func (w Workspace) readAgentEvents(ctx context.Context, stdout io.Reader, session string) (string, error) {
	progress, stop := w.startAgentProgress(ctx, session)
	defer stop()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	summary := boundedOutput{limit: 32 << 10}
	seenSession := false
	for scanner.Scan() {
		var event struct {
			Type      string          `json:"type"`
			SessionID string          `json:"sessionID"`
			Error     json.RawMessage `json:"error"`
			Part      struct {
				Text string          `json:"text"`
				Tool json.RawMessage `json:"tool"`
			} `json:"part"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil || event.Type == "" ||
			event.SessionID != "" && event.SessionID != session {
			return "", ErrAgentSession
		}
		if event.Type == "error" {
			return "", w.agentError(ctx, session, event.Error)
		}
		if event.SessionID != session {
			continue
		}
		seenSession = true
		if progress != nil {
			progress.record(ctx, event.Type, event.Part.Tool, scanner.Bytes())
		}
		switch event.Type {
		case "step_start":
			// A background command can resume OpenCode after a provisional answer.
			summary.data = summary.data[:0]
			summary.truncated = false
		case "text":
			summary.Write([]byte(event.Part.Text))
		}
	}
	if scanner.Err() != nil || !seenSession {
		return "", ErrAgentSession
	}
	if summary.truncated {
		return "", nil
	}
	return string(summary.data), nil
}

// Only surface known classifications and HTTP status codes, never provider messages or response bodies.
func (w Workspace) agentError(ctx context.Context, session string, raw json.RawMessage) error {
	var detail struct {
		Type    string `json:"type"`
		Status  int    `json:"status"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &detail) != nil {
		return ErrAgentFailed
	}
	if detail.Type != "" && detail.Type != "unknown" && !strings.HasPrefix(detail.Type, "provider.") {
		return ErrAgentFailed
	}
	// OpenCode's OpenAI token refresh can report the status only in this exact message.
	if detail.Status == 0 && detail.Message == "Request failed: 401" {
		detail.Status = 401
	}
	if detail.Status >= 400 && detail.Status <= 599 {
		w.debug(ctx, "OpenCode reported an HTTP error", "session_id", session, "opencode_status", detail.Status)
	}
	switch {
	case detail.Type == "provider.free-limit":
		return ErrAgentLimit
	case detail.Type == "provider.auth" || detail.Status == 401:
		return ErrAgentAuth
	default:
		return ErrAgentFailed
	}
}
