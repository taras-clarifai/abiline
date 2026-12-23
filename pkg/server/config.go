package server

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
	"gitlab.com/intmaker/abiline/pkg/runner"
	"go.yaml.in/yaml/v3"
)

const (
	defaultPrompt    = "{{ .UserRequest }}\n\n{{ .TaskContext }}"
	defaultMaxQueued = 100
)

var (
	errInvalidYAML     = errors.New("invalid YAML configuration")
	errInvalidAddress  = errors.New("network.host must be a loopback address and network.port must be between 0 and 65535")
	errUnixSocket      = errors.New("network.unix_socket must be an absolute socket path")
	errInvalidLimit    = errors.New("concurrency, timeouts and TTL must be positive and within range")
	errInvalidQueue    = errors.New("max_queued must be positive")
	errInvalidAgent    = errors.New("agent.name is required")
	errEffortLevels    = errors.New("agent.effort_levels accepts default, easy and hard entries with a model and optional reasoning_level, both without spaces or #")
	errDefaultEffort   = errors.New("agent.effort_levels.default is required when configuring effort levels")
	errInvalidBot      = errors.New("control_bot must be a bot mention name without @")
	errOpenCodeCommand = errors.New("invalid or unavailable agent.opencode_command")
	errSharedJail      = errors.New("shared jai commands for OpenCode, Git or hooks are unsafe; migrate to the per-task launcher in docs/upgrading.md")
	errGitCommand      = errors.New("invalid or unavailable workspace.git_command")
	errCleanupCommand  = errors.New("invalid or unavailable workspace.cleanup_command")
	errMissingCleanup  = errors.New("workspace.cleanup_command is required for launchers using {task_id}")
	errHookCommand     = errors.New("invalid or unavailable hooks.command")
	errTaskTag         = errors.New("task_tags requires valid tag names and executable setup or cleanup commands")
	errTagUnavailable  = errors.New("configured commands for the reserved task tag are unavailable")
	errTagRepositories = errors.New("task tag repositories must be a nonempty list of valid repositories")
	errTagNotAllowed   = errors.New("task tag is not allowed for this source repository")
	errIssuePrompt     = errors.New("invalid agent.issue_prompt template")
	errPRPrompt        = errors.New("invalid agent.pr_prompt template")
	errMissingAPIKey   = errors.New("ABI_AGENT_API_KEY is required")
	errSharedToken     = errors.New("ABI_AGENT_API_KEY must be different from the repository token")
	errMissingPAT      = errors.New("GITHUB_PAT or github.app is required")
	errInvalidKey      = errors.New("TASK_ENCRYPTION_KEY must be an independent 32-byte key encoded in base64")
	errMissingRoot     = errors.New("an absolute persistent root_directory or STATE_DIRECTORY is required")
	errUnsafeRoot      = errors.New("the state directory must be owned by the service account and private")
	errWorktrees       = errors.New("workspace.worktrees_directory must be a separate, absolute, symlink-free directory owned by the service account with mode 0700 or 0711")
	errInvalidLogin    = errors.New("allowed_usernames contains an invalid username")
	errProviderTokens  = errors.New("GITHUB_PAT and GITLAB_TOKEN must be different")
	errTagProvider     = errors.New("prefix task tag repositories with github: or gitlab: when both providers are configured")
	errGitLabConfig    = errors.New("gitlab requires an HTTPS URL, allowed_groups and allowed_usernames")
	errGitLabToken     = errors.New("GITLAB_TOKEN is required")
	errPassthrough     = errors.New("agent.passthrough_environment contains an invalid or reserved name")
	errReservedPrefix  = errors.New("environment.reserved_prefixes contains an invalid prefix")
	errPublishableName = errors.New("environment.publishable_names must contain only valid setup variable names")
)

type Config struct {
	GitHub        *GitHubConfig            `yaml:"github"`
	GitLab        *GitLabConfig            `yaml:"gitlab"`
	Network       NetworkConfig            `yaml:"network"`
	MaxConcurrent int                      `yaml:"max_concurrent"`
	MaxQueued     int                      `yaml:"max_queued"`
	Agent         AgentConfig              `yaml:"agent"`
	Workspace     WorkspaceConfig          `yaml:"workspace"`
	RootDirectory string                   `yaml:"root_directory"`
	Environment   EnvironmentConfig        `yaml:"environment"`
	Hooks         HooksConfig              `yaml:"hooks"`
	TaskTags      map[string]TaskTagConfig `yaml:"task_tags"`
	ControlBot    string                   `yaml:"control_bot"`

	APIKey           string             `yaml:"-"`
	GitToken         string             `yaml:"-"`
	EncryptionKey    []byte             `yaml:"-"`
	DatabasePath     string             `yaml:"-"`
	RepositoriesPath string             `yaml:"-"`
	WorktreesPath    string             `yaml:"-"`
	IssueTemplate    *template.Template `yaml:"-"`
	PRTemplate       *template.Template `yaml:"-"`
}

type GitHubConfig struct {
	AllowedUsers []string         `yaml:"allowed_usernames"`
	App          *GitHubAppConfig `yaml:"app"`
}

func (g *GitHubConfig) UnmarshalYAML(decode func(any) error) error {
	// Use the original decoder to retain KnownFields checks and source line numbers.
	type fields GitHubConfig
	if err := decode((*fields)(g)); err != nil || g.App != nil {
		return err
	}
	// YAML null skips the App decoder. Only an omitted key selects PAT authentication.
	var keys map[string]yaml.Node
	if err := decode(&keys); err != nil {
		return err
	}
	if _, present := keys["app"]; present {
		return errGitHubAppConfig
	}
	return nil
}

type GitLabConfig struct {
	URL           string   `yaml:"url"`
	AllowedUsers  []string `yaml:"allowed_usernames"`
	AllowedGroups []string `yaml:"allowed_groups"`
	Submodules    bool     `yaml:"submodules"`
}

func (c *Config) allowedUsers() []string {
	if c.GitLab != nil {
		return c.GitLab.AllowedUsers
	}
	if c.GitHub != nil {
		return c.GitHub.AllowedUsers
	}
	return nil
}

var gitLabName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func (g *GitLabConfig) validate() error {
	if g.URL == "" {
		g.URL = "https://gitlab.com"
	}
	g.URL = strings.TrimRight(g.URL, "/")
	u, err := url.Parse(g.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(g.URL, "#?% \t") || len(g.AllowedGroups) == 0 {
		return errGitLabConfig
	}
	for i, group := range g.AllowedGroups {
		if !validGitLabPath(group) {
			return errGitLabConfig
		}
		g.AllowedGroups[i] = strings.ToLower(group)
	}
	return nil
}

func validGitLabPath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		if !gitLabName.MatchString(part) || strings.Contains(part, "..") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

func (c *Config) validRepository(repo string) bool {
	if c.GitLab == nil {
		return common.ValidateGitHubRepository(repo)
	}
	repo = strings.ToLower(repo)
	return validGitLabPath(repo) && slices.ContainsFunc(c.GitLab.AllowedGroups, func(group string) bool {
		return strings.HasPrefix(repo, group+"/")
	})
}

type NetworkConfig struct {
	Host                  string `yaml:"host"`
	Port                  int    `yaml:"port"`
	UnixSocket            string `yaml:"unix_socket"`
	UnixSocketAllowOthers bool   `yaml:"unix_socket_allow_others"`
}

type AgentConfig struct {
	Name                   string                       `yaml:"name"`
	OpenCodeCommand        []string                     `yaml:"opencode_command"`
	EffortLevels           map[string]EffortLevelConfig `yaml:"effort_levels"`
	TimeoutSeconds         int64                        `yaml:"timeout_seconds"`
	PassthroughEnvironment []string                     `yaml:"passthrough_environment"`
	IssuePrompt            string                       `yaml:"issue_prompt"`
	PRPrompt               string                       `yaml:"pr_prompt"`
}

type EffortLevelConfig struct {
	Model          string `yaml:"model"`
	ReasoningLevel string `yaml:"reasoning_level"`
}

func (a AgentConfig) modelForEffort(effort string) string {
	level, ok := a.EffortLevels[effort]
	if !ok {
		level = a.EffortLevels[common.DefaultEffort]
	}
	if level.Model != "" && level.ReasoningLevel != "" {
		return level.Model + "#" + level.ReasoningLevel
	}
	return level.Model
}

type WorkspaceConfig struct {
	GitCommand         []string `yaml:"git_command"`
	CleanupCommand     []string `yaml:"cleanup_command"`
	WorktreesDirectory string   `yaml:"worktrees_directory"`
}

type EnvironmentConfig struct {
	TTLSeconds       int64    `yaml:"ttl_seconds"`
	ReservedPrefixes []string `yaml:"reserved_prefixes"`
	PublishableNames []string `yaml:"publishable_names"`
}

func (c *Config) validSetupName(name string) bool {
	return common.ValidateEnvironmentName(name) && !c.Environment.reserved(name) && !slices.Contains(c.Agent.PassthroughEnvironment, name)
}

func (c *Config) validateSetupEnvironment(environment map[string]string) error {
	for name := range environment {
		if !c.validSetupName(name) {
			return runner.ErrInvalidEnvironment
		}
	}
	return nil
}

func (e EnvironmentConfig) reserved(name string) bool {
	// Workspace cleanup runs without task variables and must use the same jail storage.
	if name == "JAI_CONFIG_DIR" {
		return true
	}
	for _, prefix := range e.ReservedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

type HooksConfig struct {
	Command        []string `yaml:"command"`
	TimeoutSeconds int64    `yaml:"timeout_seconds"`
	AfterCreate    string   `yaml:"after_create"`
	BeforeRun      string   `yaml:"before_run"`
	AfterRun       string   `yaml:"after_run"`
	BeforePublish  string   `yaml:"before_publish"`
}

type TaskTagConfig struct {
	Repositories []string `yaml:"repositories"`
	Setup        []string `yaml:"setup"`
	Cleanup      []string `yaml:"cleanup"`
}

func (tag TaskTagConfig) validate(name string, configs []*Config) error {
	if !common.ValidateTaskTag(name) || tag.Setup == nil && tag.Cleanup == nil {
		return errTaskTag
	}
	for _, command := range [][]string{tag.Setup, tag.Cleanup} {
		if command != nil && !runner.ResolveCommand(command) {
			return errTaskTag
		}
	}
	if tag.Repositories != nil && len(tag.Repositories) == 0 {
		return errTagRepositories
	}
	for _, repo := range tag.Repositories {
		provider, path, qualified := strings.Cut(repo, ":")
		if !qualified {
			if len(configs) > 1 {
				return errTagProvider
			}
			provider, path = configs[0].providerName(), repo
		}
		if !slices.ContainsFunc(configs, func(c *Config) bool {
			return c.providerName() == provider && c.validRepository(path)
		}) {
			return errTagRepositories
		}
	}
	return nil
}

func (c *Config) taskTag(name, repository string) (TaskTagConfig, error) {
	if name == "" {
		return TaskTagConfig{}, nil
	}
	tag, ok := c.TaskTags[name]
	if !ok {
		return TaskTagConfig{}, errTagUnavailable
	}
	if tag.Repositories != nil && !slices.ContainsFunc(tag.Repositories, func(allowed string) bool {
		if provider, path, ok := strings.Cut(allowed, ":"); ok {
			return provider == c.providerName() && strings.EqualFold(path, repository)
		}
		return strings.EqualFold(allowed, repository)
	}) {
		return TaskTagConfig{}, errTagNotAllowed
	}
	return tag, nil
}

func (c *Config) providerName() string {
	if c.GitLab != nil {
		return "gitlab"
	}
	return "github"
}

func (c *Config) providers() []*Config {
	if c.GitLab == nil || c.GitHub == nil {
		return []*Config{c}
	}
	gh, gl := *c, *c
	gh.GitLab = nil
	gl.GitHub = nil
	return []*Config{&gh, &gl}
}

func decodeConfig(input io.Reader) (*Config, error) {
	cfg := Config{
		Network: NetworkConfig{
			Host: "127.0.0.1",
			Port: 8765,
		},
		MaxConcurrent: 2,
		MaxQueued:     defaultMaxQueued,
		ControlBot:    mention.DefaultBot,
		Agent: AgentConfig{
			Name:            "abiline",
			OpenCodeCommand: []string{"opencode"},
			TimeoutSeconds:  3600,
			IssuePrompt:     defaultPrompt,
			PRPrompt:        defaultPrompt,
		},
		Workspace: WorkspaceConfig{
			GitCommand: []string{"/usr/bin/git"},
		},
		Environment: EnvironmentConfig{
			TTLSeconds: 2 * 24 * 60 * 60,
		},
		Hooks: HooksConfig{
			Command:        []string{"/bin/sh", "-s"},
			TimeoutSeconds: 120,
		},
	}
	if input == nil {
		return &cfg, nil
	}
	decoder := yaml.NewDecoder(input)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil && err != io.EOF {
		return nil, configYAMLError(err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%w: line %d: unexpected second YAML document", errInvalidYAML, extra.Line)
	} else if err != io.EOF {
		return nil, configYAMLError(err)
	}
	return &cfg, nil
}

func configYAMLError(err error) error {
	var details []string
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		details = slices.Clone(typeErr.Errors)
	} else {
		details = []string{strings.TrimPrefix(err.Error(), "yaml: ")}
	}
	for i, detail := range details {
		// yaml.v3 quotes the offending scalar in backticks, including any embedded backticks.
		if before, rest, ok := strings.Cut(detail, " `"); ok {
			if end := strings.LastIndexByte(rest, '`'); end >= 0 {
				details[i] = before + rest[end+1:]
			}
		}
	}
	return fmt.Errorf("%w: %s", errInvalidYAML, strings.Join(details, "; "))
}

func LoadConfigs(input io.Reader) ([]*Config, error) {
	cfg, err := decodeConfig(input)
	if err != nil {
		return nil, err
	}
	if err := cfg.prepareShared(); err != nil {
		return nil, err
	}
	configs := cfg.providers()
	for _, c := range configs {
		if err := c.prepareProvider(); err != nil {
			return nil, err
		}
	}
	if len(configs) == 2 && configs[0].configuredToken() == configs[1].configuredToken() {
		return nil, errProviderTokens
	}
	for name, tag := range cfg.TaskTags {
		if err := tag.validate(name, configs); err != nil {
			return nil, err
		}
	}
	return configs, nil
}

func (cfg *Config) prepareShared() error {
	if cfg.Network.Host == "localhost" {
		cfg.Network.Host = "127.0.0.1"
	}
	host, err := netip.ParseAddr(cfg.Network.Host)
	if err != nil || !host.Unmap().IsLoopback() || host.Zone() != "" || cfg.Network.Port < 0 || cfg.Network.Port > 65535 {
		return errInvalidAddress
	}
	if (cfg.Network.UnixSocket != "" || cfg.Network.UnixSocketAllowOthers) && !common.ValidateUnixSocketPath(cfg.Network.UnixSocket) {
		return errUnixSocket
	}
	if cfg.MaxQueued < 1 {
		return errInvalidQueue
	}
	if cfg.MaxConcurrent < 1 || !validSeconds(cfg.Agent.TimeoutSeconds) ||
		!validSeconds(cfg.Hooks.TimeoutSeconds) || !validSeconds(cfg.Environment.TTLSeconds) {
		return errInvalidLimit
	}
	if strings.TrimSpace(cfg.Agent.Name) == "" {
		return errInvalidAgent
	}
	for effort, level := range cfg.Agent.EffortLevels {
		const invalidChars = "# \t\r\n\x00"
		if !common.ValidateEffort(effort) || level.Model == "" ||
			strings.ContainsAny(level.Model, invalidChars) || strings.ContainsAny(level.ReasoningLevel, invalidChars) {
			return errEffortLevels
		}
	}
	if _, ok := cfg.Agent.EffortLevels[common.DefaultEffort]; !ok && len(cfg.Agent.EffortLevels) != 0 {
		return errDefaultEffort
	}
	if !mention.ValidBot(cfg.ControlBot) {
		return errInvalidBot
	}
	if err := cfg.prepareCommands(); err != nil {
		return err
	}
	if cfg.GitLab != nil {
		if err := cfg.GitLab.validate(); err != nil || len(cfg.GitLab.AllowedUsers) == 0 || strings.Contains(cfg.Agent.Name, ",") {
			return errGitLabConfig
		}
	}
	for _, prefix := range cfg.Environment.ReservedPrefixes {
		if !common.ValidateEnvironmentName(prefix) {
			return errReservedPrefix
		}
	}
	for _, name := range cfg.Agent.PassthroughEnvironment {
		if !common.ValidateEnvironmentName(name) || cfg.Environment.reserved(name) {
			return errPassthrough
		}
	}
	for _, name := range cfg.Environment.PublishableNames {
		if !cfg.validSetupName(name) {
			return errPublishableName
		}
	}
	cfg.IssueTemplate, err = template.New("issue").Parse(cfg.Agent.IssuePrompt)
	if err != nil {
		return errIssuePrompt
	}
	cfg.PRTemplate, err = template.New("pr").Parse(cfg.Agent.PRPrompt)
	if err != nil {
		return errPRPrompt
	}
	return cfg.prepareRoot()
}

func (cfg *Config) prepareRoot() error {
	if cfg.RootDirectory == "" {
		cfg.RootDirectory = os.Getenv("STATE_DIRECTORY")
	}
	if !filepath.IsAbs(cfg.RootDirectory) || filepath.Clean(cfg.RootDirectory) == "/" {
		return errMissingRoot
	}
	return nil
}

func (cfg *Config) prepareCommands() error {
	if !runner.ResolveCommand(cfg.Agent.OpenCodeCommand) {
		return errOpenCodeCommand
	}
	if !runner.ResolveCommand(cfg.Workspace.GitCommand) {
		return errGitCommand
	}
	cleanup := cfg.Workspace.CleanupCommand
	if cleanup != nil && (!runner.ResolveCommand(cleanup) || slices.Contains(cleanup, runner.TaskIDArgument)) {
		return errCleanupCommand
	}
	if !runner.ResolveCommand(cfg.Hooks.Command) {
		return errHookCommand
	}

	for _, argv := range [][]string{cfg.Agent.OpenCodeCommand, cfg.Workspace.GitCommand, cfg.Hooks.Command} {
		taskScoped := slices.Contains(argv, runner.TaskIDArgument)
		// Migration guard for legacy direct jai commands. Custom wrappers own their isolation policy.
		if !taskScoped && filepath.Base(argv[0]) == "jai" {
			return errSharedJail
		}
		if taskScoped && len(cleanup) == 0 {
			return errMissingCleanup
		}
	}
	return nil
}

func (c *Config) prepareProvider() error {
	validLogin := common.ValidateGitHubLogin
	if c.GitLab != nil {
		validLogin = gitLabName.MatchString
	}
	for _, login := range c.allowedUsers() {
		if !validLogin(login) {
			return errInvalidLogin
		}
	}
	if err := c.loadSecrets(); err != nil {
		return err
	}
	return c.prepareState()
}

func (c *Config) Address() string {
	return net.JoinHostPort(c.Network.Host, strconv.Itoa(c.Network.Port))
}

func (c *Config) gitBase() string {
	if c.GitLab != nil {
		return c.GitLab.URL
	}
	return "https://github.com"
}

func (c *Config) githubApp() *GitHubAppConfig {
	if c.GitHub == nil {
		return nil
	}
	return c.GitHub.App
}

// An ignored PAT still needs credential separation and redaction.
func (c *Config) configuredToken() string {
	if app := c.githubApp(); app != nil {
		return app.ignoredPAT
	}
	return c.GitToken
}

func (c *Config) loadGitCredentials() error {
	name, missing := "GITHUB_PAT", errMissingPAT
	if c.GitLab != nil {
		name, missing = "GITLAB_TOKEN", errGitLabToken
	} else if app := c.githubApp(); app != nil {
		if err := app.loadKey(); err != nil {
			return err
		}
		app.ignoredPAT = os.Getenv("GITHUB_PAT")
		return nil
	}
	c.GitToken = os.Getenv(name)
	if strings.TrimSpace(c.GitToken) == "" {
		return missing
	}
	return nil
}

func (c *Config) loadSecrets() error {
	c.APIKey = os.Getenv("ABI_AGENT_API_KEY")
	if strings.TrimSpace(c.APIKey) == "" {
		return errMissingAPIKey
	}
	if err := c.loadGitCredentials(); err != nil {
		return err
	}
	token := c.configuredToken()
	if token == c.APIKey {
		return errSharedToken
	}
	raw := os.Getenv("TASK_ENCRYPTION_KEY")
	key, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(key) != 32 || raw == c.APIKey || raw == token ||
		string(key) == c.APIKey || string(key) == token {
		return errInvalidKey
	}
	c.EncryptionKey = key
	return nil
}

func (c *Config) prepareState() error {
	if err := os.MkdirAll(filepath.Clean(c.RootDirectory), 0700); err != nil {
		return err
	}
	return c.resolveState()
}

func (c *Config) resolveRoot() error {
	root := filepath.Clean(c.RootDirectory)
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errUnsafeRoot
	}
	c.RootDirectory = root
	return nil
}

func (c *Config) resolveState() error {
	if err := c.resolveRoot(); err != nil {
		return err
	}
	root := c.RootDirectory
	c.DatabasePath = filepath.Join(root, "abiline.sqlite")
	if c.GitLab != nil {
		// Never resume queued work against a different host.
		c.DatabasePath = filepath.Join(root, fmt.Sprintf("gitlab-%.8x.sqlite", sha256.Sum256([]byte(c.GitLab.URL))))
	}
	c.RepositoriesPath = filepath.Join(root, "repositories")
	c.WorktreesPath = filepath.Join(root, "worktrees")
	if dir := c.Workspace.WorktreesDirectory; dir != "" {
		// Strict launchers may need to traverse the parent, but never the controller state.
		path, err := filepath.EvalSymlinks(dir)
		if err != nil || !filepath.IsAbs(dir) || path != dir || dir == "/" || dir == root || dir == c.RepositoriesPath {
			return errWorktrees
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) ||
			info.Mode().Perm() != 0700 && info.Mode().Perm() != 0711 {
			return errWorktrees
		}
		c.WorktreesPath = dir
	}
	return nil
}

func validSeconds(seconds int64) bool {
	return seconds > 0 && seconds <= math.MaxInt64/int64(time.Second)
}
