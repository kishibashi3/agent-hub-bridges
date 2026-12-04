package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadFiles は起動時の検証のうち GitHub に繋がない部分 (設定・表・鍵の読み込み)。
func loadFiles(dir string) (*Config, *Policy, KeyRing, error) {
	cfg, err := LoadConfig(filepath.Join(dir, "config.yaml"))
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := LoadPolicy(cfg.PolicyPath)
	if err != nil {
		return nil, nil, nil, err
	}
	keys, err := LoadKeys(cfg, p)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfg, p, keys, nil
}

func TestStartupValidation(t *testing.T) {
	edit := func(file, old, new string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			path := filepath.Join(dir, file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), old) {
				t.Fatalf("%s does not contain %q", file, old)
			}
			write(t, path, strings.Replace(string(data), old, new, 1), 0o644)
		}
	}
	token := func(content string, mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, dir string) { write(t, filepath.Join(dir, "token-k"), content, mode) }
	}
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, string)
		want   string
	}{
		{"unknown op", edit("policy.yaml", "pr.review, pr.comment", "pr.delete, pr.comment"), "unknown op"},
		{"unknown op in repos", edit("policy.yaml", "{ ops: [issue.comment, pr.comment, pr.create", "{ ops: [variable.set, pr.comment, pr.create"), "unknown op"},
		{"unknown role", edit("policy.yaml", "role: review, owners: [kishibashi3]", "role: admin, owners: [kishibashi3]"), "unknown role"},
		{"unknown owner", edit("policy.yaml", "role: review, owners: [kishibashi3]", "role: review, owners: [other]"), "unknown owner"},
		{"misspelled field", edit("policy.yaml", "\nrepos:", "\nrepo:"), "field repo not found"},
		{"duplicate member", edit("policy.yaml", `"@planner":`, `"@reviewer":`), "already defined"},
		{"scheduler member", edit("policy.yaml", `"@planner":`, `"@scheduler":`), "must not have a role"},
		{"push without prefixes", edit("policy.yaml", `push: { branch_prefixes: ["feat/", "fix/", "docs/", "test/", "refactor/"] }`, ""), "branch_prefixes"},
		{"repos without ops", edit("policy.yaml", "org-b/app: { ops: [issue.comment, pr.comment, pr.create, pr.review, push] }", "org-b/app: {}"), "ops is required"},
		{"version", edit("policy.yaml", "version: 2", "version: 1"), "version"},
		{"second document", edit("policy.yaml", "version: 2", "version: 2\n---"), "policy"},
		{"owner without key", edit("config.yaml", ", org-b: org-b }", " }"), "has no key"},
		{"key for unknown owner", edit("config.yaml", "owner_key: {", "owner_key: { other: kishibashi3,"), "not in policy owners"},
		{"unknown key name", edit("config.yaml", "owner_key: { kishibashi3: kishibashi3", "owner_key: { kishibashi3: other"), "no such key"},
		{"no policy_repo", edit("config.yaml", "policy_repo: kishibashi3/agent-hub-gateway-policy", ""), "required"},
		{"app provider", edit("config.yaml", "provider: pat", "provider: app"), "must be pat"},
		{"key file mode", token(tokenK, 0o640), "mode must be 600"},
		{"empty key file", token("\n", 0o600), "exactly one token"},
		{"two tokens in a file", token(tokenK+"\n"+tokenB+"\n", 0o600), "exactly one token"},
		{"duplicate owner, other case", edit("policy.yaml", "  org-b: {}", "  org-b: {}\n  ORG-B: {}"), "listed twice"},
		{"duplicate repo, other case", edit("policy.yaml", "\nrepos:", "\nrepos:\n  Org-B/App: { ops: [] }"), "listed twice"},
		{"invalid handle", edit("policy.yaml", `"@planner":`, `"planner":`), "invalid handle"},
		{"invalid repo name", edit("policy.yaml", "org-b/app:", "org-b/app.git:"), "invalid repo"},
		{"repo of unknown owner", edit("policy.yaml", "org-b/app:", "other/app:"), "unknown owner"},
		{"member without owners", edit("policy.yaml", "role: review, owners: [kishibashi3]", "role: review, owners: []"), "owners is empty"},
		{"role without ops", edit("policy.yaml", "review: { ops: [pr.review, pr.comment, issue.comment] }", "review: { ops: [] }"), "ops is empty"},
		{"empty branch prefix", edit("policy.yaml", `["feat/", `, `["", `), "branch_prefixes"},
		{"unparsable request_ttl", edit("config.yaml", "audit_db: audit.db", "audit_db: audit.db\nrequest_ttl: soon"), "positive duration"},
		{"zero request_ttl", edit("config.yaml", "audit_db: audit.db", "audit_db: audit.db\nrequest_ttl: 0s"), "positive duration"},
		{"key kind", edit("config.yaml", "kind: oauth", "kind: fine-grained"), "kind must be oauth"},
		{"duplicate owner_key, other case", edit("config.yaml", "owner_key: {", "owner_key: { ORG-B: org-b,"), "listed twice"},
		{"invalid policy_repo", edit("config.yaml", "policy_repo: kishibashi3/agent-hub-gateway-policy", "policy_repo: agent-hub-gateway-policy"), "policy_repo must be owner/name"},
		{"key path is a directory", edit("config.yaml", "path: token-k", "path: ."), "not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFiles(t)
			tc.mutate(t, dir)
			_, _, _, err := loadFiles(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestKeysAreSelectedByOwnerAndNotPrinted(t *testing.T) {
	_, _, keys, err := loadFiles(writeFiles(t))
	if err != nil {
		t.Fatal(err)
	}
	for owner, want := range map[string]struct{ id, token string }{
		"kishibashi3": {"pat:kishibashi3", tokenK},
		"org-b":       {"pat:org-b", tokenB},
	} {
		k := keys[owner]
		if k.ID != want.id || k.token != want.token {
			t.Errorf("%s: key = %s, token matches = %v", owner, k.ID, k.token == want.token)
		}
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if s := fmt.Sprintf(verb+" "+verb, k, keys); strings.Contains(s, "tok-") {
				t.Errorf("%s leaks the token: %s", verb, s)
			}
		}
		if strings.Contains(k.Scope, want.token) {
			t.Errorf("%s: token in scope", owner)
		}
	}
}

func TestJudge(t *testing.T) {
	cfg, p, _, err := loadFiles(writeFiles(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, op, owner, repo, want string }{
		{"@bridges-impl", opIssueComment, "kishibashi3", "agent-hub", ""},
		{"@b-planner", opIssueComment, "org-b", "app", ""},
		{"@stranger", opIssueComment, "kishibashi3", "agent-hub", reasonNoRole},
		{"@scheduler", opIssueComment, "kishibashi3", "agent-hub", reasonNoRole},
		{"@bridges-impl", opIssueComment, "org-b", "app", reasonOwnerNotAllowed},
		{"@bridges-impl", opIssueComment, "someone", "repo", reasonOwnerNotAllowed},
		{"@bridges-impl", opPRMerge, "kishibashi3", "agent-hub", reasonOpNotInRole},
		{"@b-planner", opPRMerge, "org-b", "app", reasonOpNotInRepo},
		{"@b-planner", opPRMerge, "org-b", "other", ""},
		{"@bridges-impl", opIssueComment, "kishibashi3", "agent-hub-gateway-policy", reasonOpNotInRepo},
		// 大文字小文字が違っても、表の repo の断りと repos の絞り込みは外れない
		{"@bridges-impl", opIssueComment, "Kishibashi3", "Agent-Hub-Gateway-Policy", reasonOpNotInRepo},
		{"@b-planner", opPRMerge, "Org-B", "App", reasonOpNotInRepo},
		{"@b-planner", opIssueComment, "ORG-B", "APP", ""},
		// 名前の形に合わないものは bad-args
		{"@bridges-impl", opIssueComment, "kishibashi3", "agent-hub-gateway-policy.git", reasonBadArgs},
		{"@b-planner", opPRMerge, "org-b", "app.GIT", reasonBadArgs},
		{"@bridges-impl", opIssueComment, "kishibashi3", "..", reasonBadArgs},
		{"@bridges-impl", opIssueComment, "kishibashi3", "agent-hub/x", reasonBadArgs},
		{"@bridges-impl", opIssueComment, "", "agent-hub", reasonBadArgs},
		{"@stranger", opIssueComment, "kishibashi3", "..", reasonNoRole},
	} {
		if got := p.Judge(tc.from, tc.op, tc.owner, tc.repo, cfg.PolicyRepo); got != tc.want {
			t.Errorf("Judge(%s, %s, %s/%s) = %q, want %q", tc.from, tc.op, tc.owner, tc.repo, got, tc.want)
		}
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := LoadConfig("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(cfg.PolicyPath); err != nil {
		t.Fatal(err)
	}
}
