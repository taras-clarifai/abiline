package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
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
	defaultEffort    = "medium"
)

var (
	errInvalidYAML     = errors.New("invalid YAML configuration")
	errInvalidAddress  = errors.New("server requires a loopback host and a valid port")
	errInvalidLimit    = errors.New("concurrency, timeouts and TTL must be positive and within range")
	errInvalidQueue    = errors.New("server.max_queued must be positive")
	errInvalidAgent    = errors.New("agent.name is required")
	errEffortLevels    = errors.New("agent.effort_levels requires easy, medium or hard entries with a model and optional reasoning_level, both without spaces or #")
	errInvalidBot      = errors.New("control_bot must be a bot mention name without @")
	errOpenCodeCommand = errors.New("invalid or unavailable agent.opencode_command")
	errGitCommand      = errors.New("invalid or unavailable workspace.git_command")
	errHookCommand     = errors.New("invalid or unavailable hooks.command")
	errTaskTag         = errors.New("task_tags requires valid tag names and executable setup or cleanup commands")
	errTagUnavailable  = errors.New("configured commands for the reserved task tag are unavailable")
	errTagRepositories = errors.New("task tag repositories must be a nonempty list of GitHub owner/repo names")
	errTagNotAllowed   = errors.New("task tag is not allowed for this source repository")
	errIssuePrompt     = errors.New("invalid agent.issue_prompt template")
	errPRPrompt        = errors.New("invalid agent.pr_prompt template")
	errMissingAPIKey   = errors.New("ABI_AGENT_API_KEY is required")
	errMissingPAT      = errors.New("GITHUB_PAT is required")
	errInvalidKey      = errors.New("TASK_ENCRYPTION_KEY must be an independent 32-byte key encoded in base64")
	errMissingRoot     = errors.New("an absolute persistent root_directory or STATE_DIRECTORY is required")
	errUnsafeRoot      = errors.New("the state directory must be owned by the service account and private")
	errWorktrees       = errors.New("workspace.worktrees_directory must be a separate, absolute, symlink-free directory owned by the service account with mode 0700 or 0711")
	errInvalidLogin    = errors.New("allowed_usernames must contain only GitHub usernames")
	errPassthrough     = errors.New("agent.passthrough_environment contains an invalid or reserved name")
	errReservedPrefix  = errors.New("environment.reserved_prefixes contains an invalid prefix")
	errPublishableName = errors.New("environment.publishable_names must contain only valid setup variable names")
)

type Config struct {
	Server        ServerConfig             `yaml:"server"`
	MaxConcurrent int                      `yaml:"max_concurrent"`
	Agent         AgentConfig              `yaml:"agent"`
	Workspace     WorkspaceConfig          `yaml:"workspace"`
	RootDirectory string                   `yaml:"root_directory"`
	Environment   EnvironmentConfig        `yaml:"environment"`
	Hooks         HooksConfig              `yaml:"hooks"`
	TaskTags      map[string]TaskTagConfig `yaml:"task_tags"`
	AllowedUsers  []string                 `yaml:"allowed_usernames"`
	ControlBot    string                   `yaml:"control_bot"`

	APIKey           string             `yaml:"-"`
	GitHubPAT        string             `yaml:"-"`
	EncryptionKey    []byte             `yaml:"-"`
	DatabasePath     string             `yaml:"-"`
	RepositoriesPath string             `yaml:"-"`
	WorktreesPath    string             `yaml:"-"`
	IssueTemplate    *template.Template `yaml:"-"`
	PRTemplate       *template.Template `yaml:"-"`
}

type ServerConfig struct {
	Host      string `yaml:"host"`
	Port      int    `yaml:"port"`
	MaxQueued int    `yaml:"max_queued"`
}

type AgentConfig struct {
	Name                   string                       `yaml:"name"`
	OpenCodeCommand        []string                     `yaml:"opencode_command"`
	DefaultModel           string                       `yaml:"default_model"`
	DefaultReasoningLevel  string                       `yaml:"default_reasoning_level"`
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
	if effort == "" {
		effort = defaultEffort
	}
	model, reasoning := a.DefaultModel, a.DefaultReasoningLevel
	if level, ok := a.EffortLevels[effort]; ok {
		model, reasoning = level.Model, level.ReasoningLevel
	}
	if model != "" && reasoning != "" {
		return model + "#" + reasoning
	}
	return model
}

type WorkspaceConfig struct {
	GitCommand         []string `yaml:"git_command"`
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

func (tag TaskTagConfig) validate(name string) error {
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
		if !common.ValidateGitHubRepository(repo) {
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
		return strings.EqualFold(allowed, repository)
	}) {
		return TaskTagConfig{}, errTagNotAllowed
	}
	return tag, nil
}

func decodeConfig(input io.Reader) (*Config, error) {
	cfg := Config{
		Server: ServerConfig{
			Host:      "127.0.0.1",
			Port:      8765,
			MaxQueued: defaultMaxQueued,
		},
		MaxConcurrent: 2,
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

func LoadConfig(input io.Reader) (*Config, error) {
	cfg, err := decodeConfig(input)
	if err != nil {
		return nil, err
	}
	if cfg.Server.Host == "localhost" {
		cfg.Server.Host = "127.0.0.1"
	}
	host, err := netip.ParseAddr(cfg.Server.Host)
	if err != nil || !host.Unmap().IsLoopback() || host.Zone() != "" || cfg.Server.Port < 0 || cfg.Server.Port > 65535 {
		return nil, errInvalidAddress
	}
	if cfg.Server.MaxQueued < 1 {
		return nil, errInvalidQueue
	}
	if cfg.MaxConcurrent < 1 || !validSeconds(cfg.Agent.TimeoutSeconds) ||
		!validSeconds(cfg.Hooks.TimeoutSeconds) || !validSeconds(cfg.Environment.TTLSeconds) {
		return nil, errInvalidLimit
	}
	if strings.TrimSpace(cfg.Agent.Name) == "" {
		return nil, errInvalidAgent
	}
	for effort, level := range cfg.Agent.EffortLevels {
		const invalidChars = "# \t\r\n\x00"
		if !common.ValidateEffort(effort) || level.Model == "" ||
			strings.ContainsAny(level.Model, invalidChars) || strings.ContainsAny(level.ReasoningLevel, invalidChars) {
			return nil, errEffortLevels
		}
	}
	if !mention.ValidBot(cfg.ControlBot) {
		return nil, errInvalidBot
	}
	if !runner.ResolveCommand(cfg.Agent.OpenCodeCommand) {
		return nil, errOpenCodeCommand
	}
	if !runner.ResolveCommand(cfg.Workspace.GitCommand) {
		return nil, errGitCommand
	}
	if !runner.ResolveCommand(cfg.Hooks.Command) {
		return nil, errHookCommand
	}
	for name, tag := range cfg.TaskTags {
		if err := tag.validate(name); err != nil {
			return nil, err
		}
	}
	for _, login := range cfg.AllowedUsers {
		if !common.ValidateGitHubLogin(login) {
			return nil, errInvalidLogin
		}
	}
	for _, prefix := range cfg.Environment.ReservedPrefixes {
		if !common.ValidateEnvironmentName(prefix) {
			return nil, errReservedPrefix
		}
	}
	for _, name := range cfg.Agent.PassthroughEnvironment {
		if !common.ValidateEnvironmentName(name) || cfg.Environment.reserved(name) {
			return nil, errPassthrough
		}
	}
	for _, name := range cfg.Environment.PublishableNames {
		if !cfg.validSetupName(name) {
			return nil, errPublishableName
		}
	}
	cfg.IssueTemplate, err = template.New("issue").Parse(cfg.Agent.IssuePrompt)
	if err != nil {
		return nil, errIssuePrompt
	}
	cfg.PRTemplate, err = template.New("pr").Parse(cfg.Agent.PRPrompt)
	if err != nil {
		return nil, errPRPrompt
	}
	if err := cfg.loadSecrets(); err != nil {
		return nil, err
	}
	if cfg.RootDirectory == "" {
		cfg.RootDirectory = os.Getenv("STATE_DIRECTORY")
	}
	if !filepath.IsAbs(cfg.RootDirectory) || filepath.Clean(cfg.RootDirectory) == "/" {
		return nil, errMissingRoot
	}
	if err := cfg.prepareState(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(c.Server.Port))
}

func (c *Config) loadSecrets() error {
	c.APIKey = os.Getenv("ABI_AGENT_API_KEY")
	if strings.TrimSpace(c.APIKey) == "" {
		return errMissingAPIKey
	}
	c.GitHubPAT = os.Getenv("GITHUB_PAT")
	if strings.TrimSpace(c.GitHubPAT) == "" {
		return errMissingPAT
	}
	raw := os.Getenv("TASK_ENCRYPTION_KEY")
	key, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(key) != 32 || raw == c.APIKey || raw == c.GitHubPAT ||
		string(key) == c.APIKey || string(key) == c.GitHubPAT {
		return errInvalidKey
	}
	c.EncryptionKey = key
	return nil
}

func (c *Config) prepareState() error {
	root := filepath.Clean(c.RootDirectory)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errUnsafeRoot
	}
	c.RootDirectory = root
	c.DatabasePath = filepath.Join(root, "abiline.sqlite")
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
