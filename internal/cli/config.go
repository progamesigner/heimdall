package cli

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"regexp"

	"go.yaml.in/yaml/v3"
)

type config struct {
	Version     string
	DatabaseURL string `yaml:"database_url"`
	OwnerToken  string `yaml:"owner_token"`
	PublicAddr  string `yaml:"public_addr"`
	OwnerAddr   string `yaml:"owner_addr"`
	PublicURL   string `yaml:"public_url"`
	LogLevel    string `yaml:"log_level"`
}

var variable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func loadConfig() (config, error) {
	cfg := config{PublicAddr: "127.0.0.1:7841", OwnerAddr: "127.0.0.1:7842", LogLevel: "info"}
	path := cmp.Or(os.Getenv("HEIMDALL_CONFIG_FILE"), "heimdall.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("decode %s: %w", path, err)
	}
	if cfg.Version != "1" {
		return cfg, fmt.Errorf("%s: unsupported config version %s, expected 1", path, cmp.Or(cfg.Version, "(none)"))
	}
	for _, field := range []*string{&cfg.DatabaseURL, &cfg.OwnerToken, &cfg.PublicAddr, &cfg.OwnerAddr, &cfg.PublicURL, &cfg.LogLevel} {
		*field = variable.ReplaceAllStringFunc(*field, func(match string) string {
			value, ok := os.LookupEnv(match[2 : len(match)-1])
			if !ok {
				err = fmt.Errorf("%s: unset variable %s", path, match)
			}
			return value
		})
		if err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}
