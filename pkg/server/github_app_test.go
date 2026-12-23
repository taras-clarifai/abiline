package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

func githubAppKey(t *testing.T) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.pem")
	data := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path, &key.PublicKey
}

func checkAppJWT(t *testing.T, req *http.Request, key *rsa.PublicKey) {
	t.Helper()
	raw, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) {
		return key, nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("123"), jwt.WithExpirationRequired())
	if !ok || err != nil || claims.IssuedAt == nil || time.Since(claims.IssuedAt.Time) < time.Minute ||
		time.Until(claims.ExpiresAt.Time) > 10*time.Minute {
		t.Error("expected a signed, short-lived GitHub App JWT allowing for clock skew")
	}
}

func TestGitHubInstallationInvalidConfig(t *testing.T) {
	path, _ := githubAppKey(t)
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("sensitive"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		id, installation int64
		path             string
	}{
		{0, 456, path},
		{123, -1, path},
		{123, 456, ""},
		{123, 456, "relative.pem"},
		{123, 456, path + ".missing"},
		{123, 456, bad},
	} {
		app := GitHubAppConfig{
			ID:             tt.id,
			InstallationID: tt.installation,
			PrivateKeyPath: tt.path,
		}
		if err := app.loadKey(); err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Errorf("expected safe config failure for %+v", tt)
		}
	}
}

func TestGitHubInstallationTokens(t *testing.T) {
	path, key := githubAppKey(t)
	app := &GitHubAppConfig{
		ID:             123,
		InstallationID: 456,
		PrivateKeyPath: path,
	}
	if err := app.loadKey(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var issued atomic.Int32
		transport := githubTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch req.URL.Path {
			case "/app/installations/456/access_tokens":
				if req.Method != http.MethodPost {
					t.Error("expected installation token POST")
				}
				checkAppJWT(t, req, key)
				rec.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rec, `{"token":"installation-%d","expires_at":%q}`, issued.Add(1), time.Now().Add(time.Hour).Format(time.RFC3339))
			case "/repos/org/repo":
				if req.Header.Get("Authorization") != "Bearer installation-1" {
					t.Error("API request did not use the installation token")
				}
			case "/untrusted":
				if req.Header.Get("Authorization") != "" {
					t.Error("sent an installation token to another origin")
				}
			case "/revoked":
				rec.WriteHeader(http.StatusUnauthorized)
			default:
				t.Errorf("unexpected path: %s", req.URL.Path)
			}
			return rec.Result(), nil
		})
		base, err := github.NewClient(github.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		installation := newGitHubInstallation(app, base, slog.New(slog.DiscardHandler))
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				if token, err := installation.token(t.Context()); err != nil || token != "installation-1" {
					t.Errorf("concurrent Git token: %v", err)
				}
			})
		}
		group.Wait()
		client := http.Client{Transport: installation}
		for _, url := range []string{"https://api.github.com/repos/org/repo", "https://example.org/untrusted"} {
			resp, err := client.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		time.Sleep(59 * time.Minute)
		if token, err := installation.token(t.Context()); err != nil || token != "installation-2" || issued.Load() != 2 {
			t.Fatalf("expected one refresh before expiry: %d tokens, %v", issued.Load(), err)
		}
		resp, err := client.Post("https://api.github.com/revoked", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || issued.Load() != 2 {
			t.Fatal("expected to return 401 without replaying the POST")
		}
		if token, err := installation.token(t.Context()); err != nil || token != "installation-3" {
			t.Fatalf("expected fresh credentials after rejection: %v", err)
		}
	})
}

func TestGitHubInstallationTokenFailure(t *testing.T) {
	path, _ := githubAppKey(t)
	app := &GitHubAppConfig{
		ID:             123,
		InstallationID: 456,
		PrivateKeyPath: path,
	}
	if err := app.loadKey(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	for _, status := range []int{http.StatusUnauthorized, http.StatusCreated} {
		transport := githubTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(status)
			fmt.Fprint(rec, `{"message":"sensitive","token":"sensitive","expires_at":"2000-01-01T00:00:00Z"}`)
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		base, err := github.NewClient(github.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		installation := newGitHubInstallation(app, base, slog.New(slog.NewTextHandler(&logs, nil)))
		token, err := installation.token(context.Background())
		if err == nil || token != "" || strings.Contains(err.Error()+logs.String(), "sensitive") {
			t.Errorf("HTTP %d: expected safe failure", status)
		}
	}
}

func TestGitHubInstallationRefreshCooldown(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		host := githubRetryFixture(t, configs[0], func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch calls.Add(1) {
			case 1:
				<-release
				rec.WriteHeader(http.StatusBadGateway)
			case 2:
				rec.Header().Set("Retry-After", "60")
				rec.WriteHeader(http.StatusTooManyRequests)
			default:
				fmt.Fprintf(rec, `{"token":"recovered","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
			}
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				if _, err := host.installation.token(t.Context()); !errors.Is(err, errGitHubAppToken) {
					t.Errorf("expected a shared refresh failure, got %v", err)
				}
			})
		}
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := host.installation.token(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting caller: %v", err)
		}
		close(release)
		group.Wait()
		if calls.Load() != 1 {
			t.Fatalf("concurrent failed refresh made %d requests", calls.Load())
		}
		time.Sleep(time.Second)
		for range 2 {
			if _, err := host.installation.token(t.Context()); !errors.Is(err, errGitHubAppToken) || calls.Load() != 2 {
				t.Fatalf("rate limit: %d attempts, %v", calls.Load(), err)
			}
			time.Sleep(30 * time.Second)
		}
		if token, err := host.installation.token(t.Context()); token != "recovered" || err != nil || calls.Load() != 3 {
			t.Fatalf("after cooldown: %d attempts, %v", calls.Load(), err)
		}
	})
}

func TestGitHubInstallationRequiresProtection(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var issued int
	host := githubRetryFixture(t, configs[0], func(req *http.Request) (*http.Response, error) {
		issued++
		rec := httptest.NewRecorder()
		fmt.Fprintf(rec, `{"token":"installation-%d","expires_at":%q}`, issued, time.Now().Add(time.Hour).Format(time.RFC3339))
		return rec.Result(), nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host.setTokenProtector(func(ctx context.Context, token string, _ time.Time) error {
		if token == "installation-1" {
			cancel()
		}
		return ctx.Err()
	})
	get := host.gitTokenSource()
	if token, err := get(ctx); token != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled while saving token protection: %v", err)
	}
	if token, err := get(t.Context()); token != "installation-2" || err != nil {
		t.Fatalf("expected a fresh protected credential: %v", err)
	}
}

func githubAppYAML(t *testing.T) string {
	t.Helper()
	path, _ := githubAppKey(t)
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "key")
	t.Setenv("TASK_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	return fmt.Sprintf(`agent: {opencode_command: [/bin/false]}
github:
  allowed_usernames: [maintainer]
  app:
    id: 123
    installation_id: 456
    private_key_path: %q
`, path)
}

func TestGitHubAppConfig(t *testing.T) {
	config := githubAppYAML(t) + "gitlab: {allowed_usernames: [bob], allowed_groups: [team]}"
	t.Setenv("GITLAB_TOKEN", "gitlab-token")
	for wantErrors, pat := range []string{"", "unused-pat"} {
		t.Setenv("GITHUB_PAT", pat)
		configs, err := LoadConfigs(strings.NewReader(config))
		if err != nil {
			t.Fatal(err)
		}
		if len(configs) != 2 || configs[0].GitToken != "" || configs[0].authorize("other") == nil ||
			configs[1].GitToken != "gitlab-token" || configs[1].GitHub != nil {
			t.Fatal("expected App credentials and allowlist isolated from GitLab")
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		transport := githubTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if req.URL.Path == "/app/installations/456/access_tokens" {
				fmt.Fprintf(rec, `{"token":"installation","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
			} else {
				if req.Header.Get("Authorization") != "Bearer installation" {
					t.Error("GitHub API did not use App authentication")
				}
				fmt.Fprint(rec, `{"number":42}`)
			}
			return rec.Result(), nil
		})
		host, err := newGitHubHost(configs[0], logger, github.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := host.issue(t.Context(), "owner/repo", 42); err != nil {
			t.Fatal(err)
		}
		if strings.Count(logs.String(), "level=ERROR") != wantErrors ||
			strings.Contains(logs.String(), "GITHUB_PAT") != (pat != "") || strings.Contains(logs.String(), "unused-pat") {
			t.Fatalf("unexpected credential conflict log: %s", logs.String())
		}
	}
	if _, err := LoadConfigs(strings.NewReader(strings.Replace(config, "installation_id: 456", "", 1))); !errors.Is(err, errGitHubAppConfig) {
		t.Fatalf("incomplete App configuration with a PAT: %v", err)
	}
}

func TestGitHubAppRejectsInvalidSettingsWithPAT(t *testing.T) {
	config := githubAppYAML(t)
	t.Setenv("GITHUB_PAT", "unused-pat")
	prefix, _, _ := strings.Cut(config, "  app:")
	for _, value := range []string{"", "null", "~", "{}", "{unknown: true}"} {
		if _, err := LoadConfigs(strings.NewReader(prefix + "  app: " + value)); err == nil {
			t.Errorf("accepted github.app: %q with a PAT", value)
		}
	}
	for _, field := range []string{"  unknown: true", "    unknown: true"} {
		if _, err := LoadConfigs(strings.NewReader(config + field)); !errors.Is(err, errInvalidYAML) {
			t.Errorf("expected strict YAML validation, got %v", err)
		}
	}
}

func TestGitHubAppRejectsSharedCredentials(t *testing.T) {
	config := githubAppYAML(t) + "gitlab: {allowed_usernames: [bob], allowed_groups: [team]}"
	t.Setenv("GITLAB_TOKEN", "gitlab-token")
	key := strings.Repeat("x", 32)
	encoded := base64.StdEncoding.EncodeToString([]byte(key))
	t.Setenv("TASK_ENCRYPTION_KEY", encoded)
	for pat, want := range map[string]error{
		"key":          errSharedToken,
		"gitlab-token": errProviderTokens,
		key:            errInvalidKey,
		encoded:        errInvalidKey,
	} {
		t.Setenv("GITHUB_PAT", pat)
		if _, err := LoadConfigs(strings.NewReader(config)); !errors.Is(err, want) {
			t.Errorf("shared credential: got %v, want %v", err, want)
		}
	}
}

func TestGitHubAppRepositoryAndCommentIdentity(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var installation string
	host := githubRetryFixture(t, configs[0], func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/app/installations/456/access_tokens":
			fmt.Fprintf(rec, `{"token":"installation","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/repos/owner/repo":
			fmt.Fprint(rec, `{"full_name":"owner/repo","default_branch":"main","permissions":{"push":false}}`)
		case "/repos/owner/repo/installation":
			if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ey") {
				t.Error("installation lookup needs App authentication")
			}
			fmt.Fprint(rec, installation)
		case "/repos/owner/repo/git/ref/heads/main":
			fmt.Fprint(rec, `{"ref":"refs/heads/main","object":{"sha":"2222222222222222222222222222222222222222"}}`)
		case "/repos/owner/repo/issues/42/comments":
			if req.Header.Get("Authorization") != "Bearer installation" {
				t.Error("comment recovery needs installation authentication")
			}
			fmt.Fprint(rec, `[
				{"id":10,"user":{"type":"User","id":123},"body":"<!-- abiline:status -->"},
				{"id":11,"user":{"type":"Bot"},"performed_via_github_app":{"id":789},"body":"<!-- abiline:status -->"},
				{"id":13,"user":{"type":"User"},"performed_via_github_app":{"id":123},"body":"<!-- abiline:status -->"},
				{"id":12,"user":{"type":"Bot"},"performed_via_github_app":{"id":123},"body":"<!-- abiline:status -->"}]`)
		default:
			t.Errorf("unexpected GitHub request: %s", req.URL.Path)
		}
		return rec.Result(), nil
	})
	for _, tt := range []struct {
		response string
		want     error
	}{
		{`{"id":456,"permissions":{"contents":"write"}}`, nil},
		{`{"id":456,"permissions":{"contents":"read"}}`, errNoPushAccess},
		{`{"id":789,"permissions":{"contents":"write"}}`, errNoPushAccess},
	} {
		installation = tt.response
		source := common.IssueSource{Repository: "owner/repo"}
		if err := host.verifySource(t.Context(), &source); !errors.Is(err, tt.want) {
			t.Errorf("installation %s: %v, want %v", installation, err, tt.want)
		}
	}
	target := common.Target{
		Repository: "owner/repo",
		Number:     42,
	}
	comment, err := host.findResultComment(t.Context(), target, common.StatusMarker, sql.NullInt64{})
	if err != nil || comment.id != 12 {
		t.Fatalf("recovered comment %d: %v", comment.id, err)
	}
}
