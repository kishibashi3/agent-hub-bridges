package gateway

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	tokenK = "tok-kishibashi3"
	tokenN = "tok-ntv"
)

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func examplePolicy(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../examples/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const testConfig = `
policy: policy.yaml
policy_repo: kishibashi3/agent-hub-gateway-policy
audit_db: audit.db
keys:
  provider: pat
  pats:
    kishibashi3: { path: token-k, account: kishibashi3, kind: oauth }
    ntv-contech: { path: token-n, account: k-ishibashi-ntv, kind: oauth }
  owner_key: { kishibashi3: kishibashi3, ntv-contech: ntv-contech }
`

// writeFiles は検証を通る設定・表・token ファイルを一時 dir に置く。
func writeFiles(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "policy.yaml"), examplePolicy(t), 0o644)
	write(t, filepath.Join(dir, "token-k"), tokenK+"\n", 0o600)
	write(t, filepath.Join(dir, "token-n"), tokenN+"\n", 0o600)
	write(t, filepath.Join(dir, "config.yaml"), testConfig, 0o644)
	return dir
}
