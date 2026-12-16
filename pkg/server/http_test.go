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
		check := func(path string, want int) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer test-key")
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
		check(common.EndpointTasksInit, http.StatusBadRequest)
		check(common.EndpointTasks, http.StatusBadRequest)
		check(common.EndpointTasksControl, http.StatusBadRequest)
		check(common.EndpointTasksFinalize, http.StatusBadRequest)
		check("/unknown", http.StatusNotFound)
		check(common.EndpointTasksInit, http.StatusTooManyRequests)

		time.Sleep(999 * time.Millisecond)
		check(common.EndpointTasksControl, http.StatusTooManyRequests)
		time.Sleep(time.Millisecond)
		check(common.EndpointTasksControl, http.StatusBadRequest)
		check("/unknown", http.StatusTooManyRequests)
	})
}
