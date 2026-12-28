package cli

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type profile struct {
	BaseURL       string     `yaml:"baseUrl"`
	IAMBaseURL    string     `yaml:"iamBaseUrl"`
	IAMAPIKey     string     `yaml:"iamApiKey"`
	Token         string     `yaml:"token"`
	ProducerToken string     `yaml:"producerToken"`
	WorkerToken   string     `yaml:"workerToken"`
	Auth          authConfig `yaml:"auth"`
	Admin         bool       `yaml:"admin"`
	// TLS is how to connect to the server at BaseURL.
	TLS tlsSettings `yaml:"tls,omitempty"`
}

type cliConfig struct {
	CurrentProfile string             `yaml:"currentProfile"`
	Profiles       map[string]profile `yaml:"profiles"`
}

func configPath() string {
	if v := strings.TrimSpace(os.Getenv("CODEQ_CONFIG_DIR")); v != "" {
		return filepath.Join(v, "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "./config.yaml"
	}
	return filepath.Join(home, ".codeq", "config.yaml")
}

var quotedValue = regexp.MustCompile("(!![a-z]+ )?`[^`]*`")

func loadConfig() (cliConfig, string, error) {
	path := configPath()
	var cfg cliConfig
	// #nosec G304 -- path is the operator's same-user CLI configuration path.
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cliConfig{Profiles: map[string]profile{}}, path, nil
		}
		return cfg, path, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		// The error quotes the value that is wrong, and that can be a token.
		return cliConfig{}, path, errors.New(quotedValue.ReplaceAllString(err.Error(), "a value"))
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]profile{}
	}
	return cfg, path, nil
}

func saveConfig(cfg cliConfig, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// defaultProfile is the profile of a user who names none.
const defaultProfile = "default"

func resolveProfileName(flag string, cfg cliConfig) string {
	if strings.TrimSpace(flag) != "" {
		return strings.TrimSpace(flag)
	}
	if v := strings.TrimSpace(os.Getenv("CODEQ_PROFILE")); v != "" {
		return v
	}
	if cfg.CurrentProfile != "" {
		return cfg.CurrentProfile
	}
	return defaultProfile
}
