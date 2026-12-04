package gateway

import (
	"fmt"
	"os"
	"strings"
)

// Key は owner の書き込みに使う鍵 (構成 C0: owner ごとの token ファイル)。
type Key struct {
	ID      string // 監査の key_id。値は含まない
	Account string
	Scope   string // 監査の token_scope
	token   string
}

// String は token がログや error に出ないようにする。
func (k Key) String() string { return k.ID }

// GoString は %#v でも token を出さない。
func (k Key) GoString() string { return k.ID }

// KeyRing は owner (小文字) から鍵を引く。
type KeyRing map[string]Key

// LoadKeys は表の owners と鍵の設定を突き合わせ、token ファイルを読む。
// token は起動時に 1 回だけ読む (入れ替えは再起動)。起動時に確かめた鍵だけを使うため。
func LoadKeys(cfg *Config, p *Policy) (KeyRing, error) {
	for o := range p.owners {
		if _, ok := cfg.keys.OwnerKey[o]; !ok {
			return nil, fmt.Errorf("keys: owner %q in policy has no key in keys.owner_key", o)
		}
	}
	ring := KeyRing{}
	for o, name := range cfg.keys.OwnerKey {
		if !p.owners[o] {
			return nil, fmt.Errorf("keys: keys.owner_key has %q which is not in policy owners", o)
		}
		spec := cfg.keys.PATs[name]
		token, err := readToken(spec.Path)
		if err != nil {
			return nil, fmt.Errorf("keys.pats.%s: %w", name, err)
		}
		ring[o] = Key{
			ID:      "pat:" + name,
			Account: spec.Account,
			Scope:   spec.Kind + " account=" + spec.Account + " (not narrowed by repo or op)",
			token:   token,
		}
	}
	return ring, nil
}

func readToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		return "", fmt.Errorf("%s: mode must be 600, got %o", path, mode)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("%s: must contain exactly one token", path)
	}
	return token, nil
}
