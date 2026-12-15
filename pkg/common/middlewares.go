package common

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set("X-Request-ID", id)
		ctx := WithLogScope(r.Context())
		fields := LogAttrs(ctx)
		fields.RequestID = id
		fields.Route = r.Pattern
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w}
		defer func() {
			if panicValue := recover(); panicValue != nil {
				if panicValue == http.ErrAbortHandler || recorder.written {
					panic(http.ErrAbortHandler)
				}
				logger.ErrorContext(r.Context(), "request panicked")
				ErrorJSON(recorder, http.StatusInternalServerError, "")
			}
		}()
		next.ServeHTTP(recorder, r)
	})
}

func SoftTimeoutHandler(timeout time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		recorder := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(recorder, r.WithContext(ctx))
		if !recorder.written && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			ErrorJSON(recorder, http.StatusGatewayTimeout, "")
		}
	})
}

func BearerAuth(key string, logger *slog.Logger, next http.Handler) http.Handler {
	expected := sha256.Sum256([]byte(key))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		actual := sha256.Sum256([]byte(token))
		if !ok || !strings.EqualFold(scheme, "Bearer") || key == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			logger.ErrorContext(r.Context(), "request authentication failed", LogStatus, http.StatusUnauthorized)
			w.Header().Set("WWW-Authenticate", "Bearer")
			ErrorJSON(w, http.StatusUnauthorized, "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func ErrorJSON(w http.ResponseWriter, status int, message string) {
	if message == "" {
		message = http.StatusText(status)
	}
	WriteJSON(w, status, map[string]string{"error": message})
}

type statusRecorder struct {
	http.ResponseWriter
	written bool
}

func (w *statusRecorder) WriteHeader(status int) {
	if !w.written {
		w.written = true
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *statusRecorder) Write(body []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.ResponseWriter.Write(body)
}
