package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"gitlab.com/intmaker/abiline/pkg/server"
)

// Keep the socket path within Linux's 107-byte limit even in a deeply nested state directory.
func publishSocket(state *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d/publish.sock", state.Fd())
}

// Only the controller holding the state lock can replace a socket left by a crash.
func listenPublish(ctx context.Context, state *os.File) (net.Listener, error) {
	path := publishSocket(state)
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return listenSocket(ctx, path, 0600)
}

func publishHandler(controller *server.Controller) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /publish/{task}", func(w http.ResponseWriter, r *http.Request) {
		sha, err := controller.PublishWorkspace(r.Context(), r.PathValue("task"))
		switch {
		case errors.Is(err, server.ErrPublishPending):
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintln(w, err)
		case err != nil:
			http.Error(w, err.Error(), http.StatusConflict)
		case sha == "":
			fmt.Fprintln(w, "No changes to publish.")
		default:
			fmt.Fprintln(w, "Published", sha)
		}
	})
	return mux
}

func requestPublish(ctx context.Context, root, taskID string, output io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, server.ManualPublishTimeout+15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/publish/"+taskID, nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			state, err := os.Open(root)
			if err != nil {
				return nil, err
			}
			defer state.Close()
			return (&net.Dialer{}).DialContext(ctx, "unix", publishSocket(state))
		},
	}
	resp, err := transport.RoundTrip(request)
	if err != nil {
		return fmt.Errorf("cannot reach the Abiline controller in %s: %w", root, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		if err != nil {
			return err
		}
		return fmt.Errorf("publish: %s", strings.TrimSpace(string(body)))
	}
	_, err = io.Copy(output, resp.Body)
	return err
}
