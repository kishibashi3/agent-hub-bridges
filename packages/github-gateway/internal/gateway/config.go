package gateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultRequestTTL = 30 * time.Minute

type configFile struct {
	Policy     string   `yaml:"policy"`
	PolicyRepo string   `yaml:"policy_repo"`
	AuditDB    string   `yaml:"audit_db"`
	RequestTTL string   `yaml:"request_ttl"`
	Keys       keysSpec `yaml:"keys"`
}

type keysSpec struct {
	Provider string              `yaml:"provider"`
	PATs     map[string]*patSpec `yaml:"pats"`
	OwnerKey map[string]string   `yaml:"owner_key"`
}

type patSpec struct {
	Path    string `yaml:"path"`
	Account string `yaml:"account"`
	Kind    string `yaml:"kind"`
}

// Config はゲートウェイの起動設定。
type Config struct {
	PolicyPath string
	PolicyRepo string // 小文字の "owner/name"。ここへの書き込みはコードで断る
	AuditDB    string
	RequestTTL time.Duration
	keys       keysSpec
}

// LoadConfig は起動設定を読む。相対 path は設定ファイルのある dir から解決する。
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var f configFile
	if err := decodeStrict(data, &f); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	base := filepath.Dir(path)
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	if f.Policy == "" || f.AuditDB == "" || f.PolicyRepo == "" {
		return nil, fmt.Errorf("config %s: policy, policy_repo and audit_db are required", path)
	}
	owner, repo, ok := splitRepo(f.PolicyRepo)
	if !ok {
		return nil, fmt.Errorf("config %s: policy_repo must be owner/name", path)
	}
	cfg := &Config{
		PolicyPath: resolve(f.Policy),
		PolicyRepo: owner + "/" + repo,
		AuditDB:    resolve(f.AuditDB),
		RequestTTL: defaultRequestTTL,
		keys:       f.Keys,
	}
	if f.RequestTTL != "" {
		d, err := time.ParseDuration(f.RequestTTL)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("config %s: request_ttl must be a positive duration", path)
		}
		cfg.RequestTTL = d
	}
	for name, p := range cfg.keys.PATs {
		if p == nil || p.Path == "" || p.Account == "" {
			return nil, fmt.Errorf("config %s: keys.pats.%s: path and account are required", path, name)
		}
		if p.Kind != "oauth" {
			return nil, fmt.Errorf("config %s: keys.pats.%s: kind must be oauth (only configuration C0 is supported)", path, name)
		}
		p.Path = resolve(p.Path)
	}
	if cfg.keys.Provider != "pat" {
		return nil, errors.New("config: keys.provider must be pat (only configuration C0 is supported)")
	}
	lowered := map[string]string{}
	for o, k := range cfg.keys.OwnerKey {
		lo := strings.ToLower(o)
		if _, dup := lowered[lo]; dup {
			return nil, fmt.Errorf("config: keys.owner_key: %q is listed twice (case-insensitive)", o)
		}
		if _, ok := cfg.keys.PATs[k]; !ok {
			return nil, fmt.Errorf("config: keys.owner_key.%s: no such key %q", o, k)
		}
		lowered[lo] = k
	}
	cfg.keys.OwnerKey = lowered
	return cfg, nil
}
