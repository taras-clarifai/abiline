package abicli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gitlab.com/intmaker/abiline/pkg/common"
)

var errInvalidState = errors.New("invalid or unconfirmed init state")

type dispatchState struct {
	Request common.SubmitRequest `json:"request"`
	Tag     string               `json:"tag,omitempty"`
}

func loadState(path string) (dispatchState, error) {
	var state dispatchState
	data, err := readLimited(path, 512<<10)
	if err != nil {
		return state, fmt.Errorf("read dispatch state: %w", err)
	}
	if json.Unmarshal(data, &state) != nil || !taskIDPattern.MatchString(state.Request.TaskID) ||
		!validTarget(state.Request.Target) || state.Request.Message == "" {
		return state, errInvalidState
	}
	return state, nil
}

func (s dispatchState) save(path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".abi-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(s)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	// Claim a new path before contacting the server. Only a confirmed reservation replaces it.
	if s.Request.TaskID == "" {
		return os.Link(file.Name(), path)
	}
	return os.Rename(file.Name(), path)
}

func (s dispatchState) writeOutputs() error {
	path := os.Getenv("GITHUB_OUTPUT")
	if path == "" {
		return nil
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return fmt.Errorf("open GITHUB_OUTPUT: %w", err)
	}
	_, err = fmt.Fprintf(file, "task_id=%s\n", s.Request.TaskID)
	if err == nil && s.Tag != "" {
		_, err = fmt.Fprintf(file, "task_tag=%s\n", s.Tag)
	}
	return errors.Join(err, file.Close())
}
