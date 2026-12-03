package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// fileConfig is the JSON configuration file. Flags and environment
// variables take precedence over it.
type fileConfig struct {
	Server string `json:"server"`
	Token  string `json:"token"`
}

// defaultConfigPaths are tried in order when --config is not given.
func defaultConfigPaths() []string {
	paths := []string{"config.json"}
	if dir, err := os.UserConfigDir(); err == nil {
		paths = append(paths, filepath.Join(dir, "tritunnel", "config.json"))
	}
	return paths
}

// loadConfig reads path. An explicit path must exist; otherwise the default
// locations are optional.
func loadConfig(path string) (fileConfig, error) {
	var config fileConfig
	candidates := []string{path}
	if path == "" {
		candidates = defaultConfigPaths()
	}
	for _, candidate := range candidates {
		data, err := os.ReadFile(candidate)
		if errors.Is(err, fs.ErrNotExist) && path == "" {
			continue
		}
		if err != nil {
			return config, fmt.Errorf("read config: %w", err)
		}
		if err := json.Unmarshal(data, &config); err != nil {
			return config, fmt.Errorf("parse %s: %w", candidate, err)
		}
		return config, nil
	}
	return config, nil
}
