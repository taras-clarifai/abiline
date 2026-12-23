package server

import (
	"context"
	"crypto/rsa"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-github/v93/github"
)

var (
	errGitHubAppConfig = errors.New("github.app requires positive id and installation_id and an absolute private_key_path")
	errGitHubAppKey    = errors.New("github.app.private_key_path must point to a readable RSA private key in PEM format")
	errGitHubAppToken  = errors.New("could not obtain a GitHub App installation token")
)

type GitHubAppConfig struct {
	ID             int64  `yaml:"id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyPath string `yaml:"private_key_path"`
	key            *rsa.PrivateKey
	ignoredPAT     string
}

func (a *GitHubAppConfig) loadKey() error {
	if a.ID <= 0 || a.InstallationID <= 0 || !filepath.IsAbs(a.PrivateKeyPath) {
		return errGitHubAppConfig
	}
	data, err := os.ReadFile(a.PrivateKeyPath)
	if err != nil {
		return errGitHubAppKey
	}
	a.key, err = jwt.ParseRSAPrivateKeyFromPEM(data)
	if err != nil {
		return errGitHubAppKey
	}
	return nil
}

type githubInstallation struct {
	app     *GitHubAppConfig
	base    *github.Client
	logger  *slog.Logger
	protect func(context.Context, string, time.Time) error
	refresh chan struct{}
	retryAt time.Time // Protected by refresh.
	current atomic.Pointer[installationToken]
}

type installationToken struct {
	value     string
	expires   time.Time
	transport http.RoundTripper
}

func newGitHubInstallation(app *GitHubAppConfig, base *github.Client, logger *slog.Logger) *githubInstallation {
	return &githubInstallation{
		app:     app,
		base:    base,
		logger:  logger,
		refresh: make(chan struct{}, 1),
	}
}

func (i *githubInstallation) appClient() (*github.Client, error) {
	now := time.Now()
	claims := jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(i.app.ID, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(i.app.key)
	if err != nil {
		return nil, errGitHubAppKey
	}
	return i.base.Clone(github.WithTimeout(requestTimeout), github.WithAuthToken(signed))
}

func (i *githubInstallation) credential(ctx context.Context) (*installationToken, error) {
	// Serialize refreshes across all three API clients and Git, while respecting caller deadlines.
	select {
	case i.refresh <- struct{}{}:
		defer func() { <-i.refresh }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached := i.current.Load(); cached != nil && time.Until(cached.expires) > 2*time.Minute {
		return cached, nil
	}
	if time.Now().Before(i.retryAt) {
		return nil, errGitHubAppToken
	}

	fresh, err := i.requestToken(ctx)
	if err != nil {
		return nil, err
	}
	if i.protect != nil && i.protect(ctx, fresh.value, fresh.expires) != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i.retryAt = time.Now().Add(time.Second)
		return nil, errGitHubAppToken
	}
	i.current.Store(fresh)
	return fresh, nil
}

func (i *githubInstallation) requestToken(ctx context.Context) (*installationToken, error) {
	client, err := i.appClient()
	if err != nil {
		return nil, err
	}
	token, resp, err := client.Apps.CreateInstallationToken(ctx, i.app.InstallationID, &github.InstallationTokenOptions{})
	if err != nil || strings.TrimSpace(token.GetToken()) == "" || !token.GetExpiresAt().Time.After(time.Now()) {
		return nil, i.tokenRequestError(ctx, resp)
	}
	// Reuse go-github's credential scoping, including on redirects.
	authorized, err := i.base.Clone(github.WithAuthToken(token.GetToken()))
	if err != nil {
		return nil, err
	}
	return &installationToken{
		value:     token.GetToken(),
		expires:   token.GetExpiresAt().Time,
		transport: authorized.Client().Transport,
	}, nil
}

func (i *githubInstallation) tokenRequestError(ctx context.Context, resp *github.Response) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Share failures with queued callers, even when GitHub gives no retry deadline.
	delay := time.Second
	var response *http.Response
	if resp != nil && resp.Response != nil {
		response = resp.Response
		retryAfter, limited := githubRetryAfter(response)
		if limited && retryAfter <= 0 {
			retryAfter = time.Minute
		}
		delay = max(delay, retryAfter)
	}
	i.retryAt = time.Now().Add(delay)
	logFailure(i.logger, ctx, "GitHub App authentication failed", errGitHubAppToken.Error(), response)
	return errGitHubAppToken
}

func (i *githubInstallation) token(ctx context.Context) (string, error) {
	current, err := i.credential(ctx)
	if err != nil {
		return "", err
	}
	return current.value, nil
}

func (i *githubInstallation) RoundTrip(req *http.Request) (*http.Response, error) {
	current, err := i.credential(req.Context())
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	resp, err := current.transport.RoundTrip(req)
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		i.current.CompareAndSwap(current, nil)
	}
	return resp, err
}
