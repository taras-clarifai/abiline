//go:build integration

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/abicli"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/server"
)

type stopDuringValidation func()

func (s stopDuringValidation) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "gitlab.com" && r.URL.Path == "/api/v4/projects/7" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"id":7,"path_with_namespace":"owner/repo","namespace":{"kind":"group"}}`)),
		}, nil
	}
	s()
	select {
	case <-time.After(200 * time.Millisecond):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)),
		Header:     make(http.Header),
	}, nil
}

func TestIntegrationSocketDirectory(t *testing.T) {
	dir := t.TempDir()
	cfg := server.NetworkConfig{
		UnixSocket:            filepath.Join(dir, "abi.sock"),
		UnixSocketAllowOthers: true,
	}
	for mode, want := range map[os.FileMode]error{0750: errSocketTraversal, 0777: errSocketDirectory} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := listenUnix(t.Context(), cfg); !errors.Is(err, want) {
			t.Fatalf("directory mode %04o: got %v, want %v", mode, err, want)
		}
	}
}

func testUnixSocketPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "abi.sock")
}

func TestIntegrationUnixSocketReplacedAfterCrash(t *testing.T) {
	path := testUnixSocketPath(t)
	// A socket file left by a crash: bound, but no live listener holds it.
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket not created: %v, %v", info, err)
	}
	cfg := server.NetworkConfig{UnixSocket: path}
	listener, err := listenUnix(t.Context(), cfg)
	if err != nil {
		t.Fatalf("listenUnix did not replace a stale socket: %v", err)
	}
	defer listener.Close()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("fresh listener does not accept connections: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationUnixSocketPreservesRegularFile(t *testing.T) {
	path := testUnixSocketPath(t)
	if err := os.WriteFile(path, []byte("not a socket"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := server.NetworkConfig{UnixSocket: path}
	if _, err := listenUnix(t.Context(), cfg); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("listenUnix with a regular file: got %v, want EADDRINUSE", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "not a socket" {
		t.Fatalf("non-socket file was modified: %v, %q", err, data)
	}
}

func TestIntegrationLifecycle(t *testing.T) {
	t.Run("group", func(t *testing.T) {
		testLifecycle(t, "", 0750, 0660)
	})
	t.Run("remapped", func(t *testing.T) {
		testLifecycle(t, ", unix_socket_allow_others: true", 0751, 0662)
	})
}

func testLifecycle(t *testing.T, socketOptions string, dirMode, socketMode os.FileMode) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	transport := http.DefaultTransport
	http.DefaultTransport = stopDuringValidation(cancel)
	defer func() { http.DefaultTransport = transport }()
	// A valid state directory can exceed the Linux Unix socket path limit.
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), strings.Repeat("state", 22)))
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	t.Setenv("GITHUB_PAT", "dummy-github-pat")
	t.Setenv("GITLAB_TOKEN", "dummy-gitlab-token")
	t.Setenv("TASK_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("PATH", t.TempDir())
	if err := os.Symlink("/bin/false", filepath.Join(os.Getenv("PATH"), "controller-opencode")); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "abiline.yml")
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, dirMode); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(runtimeDir, "abi.sock")
	settings := `network: {port: 0, unix_socket: ` + socket + socketOptions + `}
agent: {opencode_command: [controller-opencode]}
github: {}
gitlab: {allowed_usernames: [alice], allowed_groups: [owner]}
`
	if err := os.WriteFile(config, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}

	logs, writer := io.Pipe()
	defer logs.Close()
	exited := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"-config", config}, writer)
		writer.CloseWithError(err)
		exited <- err
	}()
	defer context.AfterFunc(ctx, func() { logs.CloseWithError(ctx.Err()) })()

	var event struct {
		Message string `json:"msg"`
		Address string `json:"address"`
		Level   string `json:"level"`
	}
	decoder := json.NewDecoder(logs)
	debug := false
	for event.Message != "listening" {
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		debug = debug || event.Level == "DEBUG"
	}
	if !debug || event.Address == "" {
		t.Fatalf("expected debug logs and listening address, got %+v", event)
	}
	go io.Copy(io.Discard, logs)
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Second,
	}
	response, err := client.Get("http://" + event.Address + "/")
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("unexpected status: %d", response.StatusCode)
	}
	databasePath := filepath.Join(os.Getenv("STATE_DIRECTORY"), "abiline.sqlite")
	if _, err := os.Stat(databasePath); err != nil {
		t.Fatalf("startup did not create its persistent database: %v", err)
	}
	if files, err := filepath.Glob(filepath.Join(os.Getenv("STATE_DIRECTORY"), "gitlab-*.sqlite")); err != nil || len(files) != 1 {
		t.Fatalf("expected a separate GitLab database: %v, %v", files, err)
	}
	response, err = client.Post("http://"+event.Address+"/events", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected authenticated GitLab endpoint, got %s", response.Status)
	}
	info, err := os.Stat(socket)
	if err != nil || info.Mode() != os.ModeSocket|socketMode {
		t.Fatalf("expected socket with mode %04o: %v, %v", socketMode, info, err)
	}
	private := filepath.Join(os.Getenv("STATE_DIRECTORY"), "publish.sock")
	if info, err := os.Stat(private); err != nil || info.Mode() != os.ModeSocket|0600 {
		t.Fatalf("expected an owner-only publish socket: %v, %v", info, err)
	}
	const taskID = "task_410ad78f-10db-4158-af7b-f4fc7c64b0c1"
	t.Run("publish", func(t *testing.T) {
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("ABI_AGENT_API_KEY", "")
		t.Setenv("TASK_ENCRYPTION_KEY", "")
		t.Setenv("GITHUB_PAT", "")
		t.Setenv("GITLAB_TOKEN", "")
		for id, want := range map[string]string{"../" + taskID: "usage: abiline publish", taskID: "task not found"} {
			err := runLocal(ctx, "publish", []string{"-config", config, id}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("publish %s: got %v, want %q", id, err, want)
			}
		}
	})
	payload := filepath.Join(t.TempDir(), "event.json")
	const closed = `{"object_kind":"issue","project":{"id":7},"object_attributes":{"iid":42,"action":"close"}}`
	if err := os.WriteFile(payload, []byte(closed), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ABI_SERVER_URL", "unix://"+socket)
	args := []string{"gitlab", "--event", payload}
	t.Setenv("ABI_AGENT_API_KEY", "wrong")
	if err := abicli.Run(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected socket authentication failure, got %v", err)
	}
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	var log strings.Builder
	if err := abicli.Run(ctx, args, &log); err != nil || !strings.Contains(log.String(), "POST /events -> 204") {
		t.Fatalf("socket dispatch: %v, %s", err, &log)
	}
	competing, stopCompeting := context.WithTimeout(ctx, time.Second)
	defer stopCompeting()
	if err := run(competing, []string{"-config", config}, io.Discard); !errors.Is(err, db.ErrStateLocked) {
		t.Fatalf("expected state lock error for competing controller, got %v", err)
	}

	const body = `{"target":{"type":"issue","repository":"owner/repo","number":1},"event":{"type":"issue_comment","id":"1"}}`
	request, err := http.NewRequest(http.MethodPost, "http://"+event.Address+"/tasks/init", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer dummy-api-key")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("in-flight validation after shutdown signal returned %s, want %d (request must survive the drain window)", response.Status, http.StatusNotFound)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not shut down")
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket not removed at shutdown: %v", err)
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publish socket not removed at shutdown: %v", err)
	}
	restart, stopRestart := context.WithTimeout(context.Background(), time.Second)
	defer stopRestart()
	conn, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	_, insertErr := db.New(conn).ReserveTask(restart, db.ReserveTaskParams{
		ID:               "task_fixture",
		OriginType:       "issue",
		OriginRepository: "owner/tracker",
		OriginNumber:     1,
		SourceRepository: "owner/source",
		BaseBranch:       "main",
		InitialEventType: "issue_comment",
		InitialEventID:   "123",
	})
	if err := errors.Join(insertErr, conn.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := db.Open(restart, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	pending, err := reopened.ListUnresolvedReservations(restart)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "task_fixture" {
		t.Fatalf("pending reservations after reopen: %v", pending)
	}
}

func TestIntegrationGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inFlight := make(chan struct{})
	release := make(chan struct{})
	transport := http.DefaultTransport
	http.DefaultTransport = drainValidationTransport{inFlight: inFlight, release: release}
	defer func() { http.DefaultTransport = transport }()

	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	t.Setenv("GITHUB_PAT", "dummy-github-pat")
	t.Setenv("TASK_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("PATH", t.TempDir())
	config := filepath.Join(t.TempDir(), "abiline.yml")
	settings := `network: {port: 0}
agent: {opencode_command: [/bin/false]}
github: {}
`
	if err := os.WriteFile(config, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}

	logs, writer := io.Pipe()
	defer logs.Close()
	exited := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"-config", config}, writer)
		writer.CloseWithError(err)
		exited <- err
	}()
	defer context.AfterFunc(ctx, func() { logs.CloseWithError(ctx.Err()) })()

	var event struct {
		Message string `json:"msg"`
		Address string `json:"address"`
	}
	decoder := json.NewDecoder(logs)
	for event.Message != "listening" {
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
	}
	go io.Copy(io.Discard, logs)

	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	const body = `{"target":{"type":"issue","repository":"owner/repo","number":1},"event":{"type":"issue_comment","id":"1"}}`
	request, err := http.NewRequest(http.MethodPost, "http://"+event.Address+"/tasks/init", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer dummy-api-key")
	type result struct {
		resp *http.Response
		err  error
	}
	response := make(chan result, 1)
	go func() {
		resp, err := client.Do(request)
		response <- result{resp, err}
	}()

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("validation request never reached the blocking transport")
	}

	cancel()

	select {
	case <-response:
		t.Fatal("in-flight request was aborted immediately instead of draining")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case res := <-response:
		if res.err != nil {
			t.Fatalf("request failed during drain: %v", res.err)
		}
		defer res.resp.Body.Close()
		if res.resp.StatusCode == http.StatusServiceUnavailable {
			t.Fatalf("in-flight request was cancelled (503) during drain instead of completing; got %s", res.resp.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not complete during the drain window")
	}

	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("controller did not shut down cleanly: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("controller did not shut down")
	}
}

type drainValidationTransport struct {
	inFlight chan<- struct{}
	release  <-chan struct{}
}

func (d drainValidationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "api.github.com" && r.URL.Path == "/repos/owner/repo/issues/1" {
		d.inFlight <- struct{}{}
		select {
		case <-d.release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)),
		Header:     make(http.Header),
	}, nil
}
