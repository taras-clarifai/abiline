package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Keep one encrypted history for all workspaces and pending feedback. Restored
// tokens are only for secret checks, never for authentication.
func (s *Service) restoreProtectedTokens(ctx context.Context) error {
	s.protectedTokens = make(map[string]int64)
	saved, err := s.store.GetProtectedTokens(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	value, err := s.cipher.Open("protected_tokens", "1", "history", saved)
	if err != nil || json.Unmarshal([]byte(value), &s.protectedTokens) != nil || s.protectedTokens == nil {
		return errTaskData
	}
	if s.pruneProtectedTokens() {
		return s.saveProtectedTokens(ctx)
	}
	return nil
}

func (s *Service) pruneProtectedTokens() bool {
	before := len(s.protectedTokens)
	now := time.Now().Unix()
	for token, expiry := range s.protectedTokens {
		if expiry <= now {
			delete(s.protectedTokens, token)
		}
	}
	return len(s.protectedTokens) != before
}

func (s *Service) protectToken(ctx context.Context, token string, expires time.Time) error {
	s.tokensMu.Lock()
	defer s.tokensMu.Unlock()
	s.pruneProtectedTokens()
	s.protectedTokens[token] = expires.Unix()
	return s.saveProtectedTokens(ctx)
}

func (s *Service) saveProtectedTokens(ctx context.Context) error {
	data, err := json.Marshal(s.protectedTokens)
	if err != nil {
		return errTaskData
	}
	if err := s.store.SaveProtectedTokens(ctx, s.cipher.Seal("protected_tokens", "1", "history", string(data))); err != nil {
		s.logError(ctx, "cannot save token protection history", err)
		return errExecutionState
	}
	return nil
}

func (s *Service) appendProtectedTokens(secrets []string) []string {
	now := time.Now().Unix()
	for _, service := range s.controller.services {
		service.tokensMu.Lock()
		for token, expiry := range service.protectedTokens {
			if expiry > now {
				secrets = append(secrets, token)
			}
		}
		service.tokensMu.Unlock()
	}
	return secrets
}
