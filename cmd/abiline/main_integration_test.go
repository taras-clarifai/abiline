//go:build integration

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

type stopDuringValidation func()

func (s stopDuringValidation) RoundTrip(r *http.Request) (*http.Response, error) {
	s()
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestIntegrationLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	transport := http.DefaultTransport
	http.DefaultTransport = stopDuringValidation(cancel)
	defer func() { http.DefaultTransport = transport }()
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	t.Setenv("GITHUB_PAT", "dummy-github-pat")
	t.Setenv("TASK_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("PATH", t.TempDir())
	config := filepath.Join(t.TempDir(), "abiline.yml")
	if err := os.WriteFile(config, []byte("server: {port: 0}\nagent: {opencode_command: [/bin/false]}\n"), 0600); err != nil {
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
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("interrupted validation returned %s, want 503", response.Status)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not shut down")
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
