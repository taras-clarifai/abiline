package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestHTTPRateLimitSharesBurstAndRefills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &Service{
			cfg: &Config{
				APIKey: "test-key",
			},
			logger: slog.New(slog.DiscardHandler),
		}
		handler := service.Handler()
		check := func(path, key string, want int) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+key)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != want {
				t.Fatalf("POST %s = %d, want %d", path, res.Code, want)
			}
			if want == http.StatusTooManyRequests &&
				(res.Header().Get("Retry-After") != "1" || res.Header().Get("X-Request-ID") == "") {
				t.Fatalf("rate-limited response headers = %v", res.Header())
			}
		}
		for range 4 {
			check(common.EndpointTasksInit, "invalid", http.StatusUnauthorized)
		}
		check("/unknown", "test-key", http.StatusNotFound)
		check(common.EndpointTasks, "invalid", http.StatusTooManyRequests)
		check("/unknown", "", http.StatusTooManyRequests)

		check(common.EndpointTasksControl, "test-key", http.StatusBadRequest)
		check(common.EndpointTasksFinalize, "test-key", http.StatusBadRequest)
		check(common.EndpointTasksInit, "test-key", http.StatusBadRequest)
		check(common.EndpointTasks, "test-key", http.StatusBadRequest)
		check(common.EndpointTasksInit, "test-key", http.StatusBadRequest)
		check(common.EndpointTasksInit, "test-key", http.StatusTooManyRequests)

		time.Sleep(999 * time.Millisecond)
		check(common.EndpointTasksControl, "test-key", http.StatusTooManyRequests)
		time.Sleep(time.Millisecond)
		check(common.EndpointTasksControl, "test-key", http.StatusBadRequest)
		check(common.EndpointTasks, "test-key", http.StatusTooManyRequests)
		check("/unknown", "", http.StatusNotFound)
		check(common.EndpointTasks, "invalid", http.StatusTooManyRequests)
	})
}
