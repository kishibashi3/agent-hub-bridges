// Package gateway は GitHub ゲートウェイ peer の本体 (issue #407)。
// 仕様は docs/design-github-gateway.md。
package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// op の語彙 (設計書 §3.1)。表に書けるのはこれだけで、他は起動時の検証で落ちる。
const (
	opIssueCreate  = "issue.create"
	opIssueComment = "issue.comment"
	opIssueClose   = "issue.close"
	opIssueReopen  = "issue.reopen"
	opIssueLabel   = "issue.label"
	opPRCreate     = "pr.create"
	opPRComment    = "pr.comment"
	opPRReview     = "pr.review"
	opPRMerge      = "pr.merge"
	opPush         = "push"
	opTokenRead    = "token.read"
	opPing         = "ping"
)

var knownOps = []string{
	opIssueCreate, opIssueComment, opIssueClose, opIssueReopen, opIssueLabel,
	opPRCreate, opPRComment, opPRReview, opPRMerge, opPush, opTokenRead,
}

// 断る理由の語彙 (設計書 §3.4)。
const (
	reasonNoRole          = "no-role"
	reasonOwnerNotAllowed = "owner-not-allowed"
	reasonOpNotInRole     = "op-not-in-role"
	reasonOpNotInRepo     = "op-not-in-repo"
	reasonBadArgs         = "bad-args"
	reasonExpired         = "expired"
	reasonKeyUnavailable  = "key-unavailable"
	reasonInterrupted     = "interrupted" // 判定の途中で落ちた依頼 (起動時に断る)
)

// schedulerHandle には役を付けない (§3.1)。付けると /run_in 経由で誰でもその役で実行させられる。
const schedulerHandle = "@scheduler"

var (
	ownerRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	handleRe = regexp.MustCompile(`^@[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

type policyFile struct {
	Version int                    `yaml:"version"`
	Owners  map[string]*struct{}   `yaml:"owners"`
	Roles   map[string]*roleSpec   `yaml:"roles"`
	Members map[string]*memberSpec `yaml:"members"`
	Repos   map[string]*repoSpec   `yaml:"repos"`
}

type roleSpec struct {
	Ops  []string  `yaml:"ops"`
	Push *pushSpec `yaml:"push"`
}

type pushSpec struct {
	BranchPrefixes []string `yaml:"branch_prefixes"`
}

type memberSpec struct {
	Role   string   `yaml:"role"`
	Owners []string `yaml:"owners"`
}

type repoSpec struct {
	Ops *[]string `yaml:"ops"`
}

// Policy は検証を通った表。owner と repo は GitHub が大文字小文字を区別しないので小文字で持つ。
type Policy struct {
	// SHA は監査の policy_sha に書く値。表は手元のファイルから読むので commit sha ではなく内容の sha256。
	SHA     string
	owners  map[string]bool
	roles   map[string][]string
	members map[string]member
	repos   map[string][]string
}

type member struct {
	role   string
	owners []string
}

// LoadPolicy は表を読んで検証する。1 つでも通らなければ error。
func LoadPolicy(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	p, err := parsePolicy(data)
	if err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	return p, nil
}

// decodeStrict は未知の欄と 2 つ目の document を error にする。
// 綴り違いの欄 (repos → repo など) を黙って捨てると、狭めたつもりの表が広いまま動くため。
func decodeStrict(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("only one YAML document is allowed")
	}
	return nil
}

func parsePolicy(data []byte) (*Policy, error) {
	var f policyFile
	if err := decodeStrict(data, &f); err != nil {
		return nil, err
	}
	if f.Version != 2 {
		return nil, fmt.Errorf("version must be 2, got %d", f.Version)
	}
	sum := sha256.Sum256(data)
	p := &Policy{
		SHA:     "sha256:" + hex.EncodeToString(sum[:]),
		owners:  map[string]bool{},
		roles:   map[string][]string{},
		members: map[string]member{},
		repos:   map[string][]string{},
	}
	if len(f.Owners) == 0 {
		return nil, errors.New("owners is empty")
	}
	for name := range f.Owners {
		if !ownerRe.MatchString(name) {
			return nil, fmt.Errorf("owners: invalid owner %q", name)
		}
		key := strings.ToLower(name)
		if p.owners[key] {
			return nil, fmt.Errorf("owners: %q is listed twice (case-insensitive)", name)
		}
		p.owners[key] = true
	}
	if len(f.Roles) == 0 {
		return nil, errors.New("roles is empty")
	}
	for name, r := range f.Roles {
		if r == nil || len(r.Ops) == 0 {
			return nil, fmt.Errorf("roles.%s: ops is empty", name)
		}
		if err := checkOps(r.Ops); err != nil {
			return nil, fmt.Errorf("roles.%s: %w", name, err)
		}
		if slices.Contains(r.Ops, opPush) {
			if r.Push == nil || len(r.Push.BranchPrefixes) == 0 || slices.Contains(r.Push.BranchPrefixes, "") {
				return nil, fmt.Errorf("roles.%s: push requires non-empty push.branch_prefixes", name)
			}
		}
		p.roles[name] = r.Ops
	}
	if len(f.Members) == 0 {
		return nil, errors.New("members is empty")
	}
	for handle, m := range f.Members {
		if !handleRe.MatchString(handle) {
			return nil, fmt.Errorf("members: invalid handle %q (want @name)", handle)
		}
		if strings.EqualFold(handle, schedulerHandle) {
			return nil, fmt.Errorf("members: %s must not have a role", schedulerHandle)
		}
		if m == nil {
			return nil, fmt.Errorf("members.%s: empty", handle)
		}
		if _, ok := p.roles[m.Role]; !ok {
			return nil, fmt.Errorf("members.%s: unknown role %q", handle, m.Role)
		}
		if len(m.Owners) == 0 {
			return nil, fmt.Errorf("members.%s: owners is empty", handle)
		}
		mem := member{role: m.Role}
		for _, o := range m.Owners {
			key := strings.ToLower(o)
			if !p.owners[key] {
				return nil, fmt.Errorf("members.%s: unknown owner %q", handle, o)
			}
			mem.owners = append(mem.owners, key)
		}
		p.members[handle] = mem
	}
	for full, r := range f.Repos {
		owner, repo, ok := splitRepo(full)
		if !ok {
			return nil, fmt.Errorf("repos: invalid repo %q (want owner/name)", full)
		}
		if !p.owners[owner] {
			return nil, fmt.Errorf("repos.%s: unknown owner", full)
		}
		if r == nil || r.Ops == nil {
			return nil, fmt.Errorf("repos.%s: ops is required (use [] to allow nothing)", full)
		}
		if err := checkOps(*r.Ops); err != nil {
			return nil, fmt.Errorf("repos.%s: %w", full, err)
		}
		key := owner + "/" + repo
		if _, dup := p.repos[key]; dup {
			return nil, fmt.Errorf("repos: %q is listed twice (case-insensitive)", full)
		}
		p.repos[key] = *r.Ops
	}
	return p, nil
}

func checkOps(ops []string) error {
	for _, op := range ops {
		if !slices.Contains(knownOps, op) {
			return fmt.Errorf("unknown op %q", op)
		}
	}
	return nil
}

// splitRepo は "owner/name" を小文字の owner と name に分ける。
func splitRepo(full string) (owner, repo string, ok bool) {
	owner, repo, found := strings.Cut(full, "/")
	if !found || !ownerRe.MatchString(owner) || !repoRe.MatchString(repo) {
		return "", "", false
	}
	repo = strings.ToLower(repo)
	if repo == "." || repo == ".." || strings.HasSuffix(repo, ".git") {
		return "", "", false
	}
	return strings.ToLower(owner), repo, true
}

// Role は送り主の役を返す。members に無ければ ok=false。
func (p *Policy) Role(from string) (string, bool) {
	m, ok := p.members[from]
	return m.role, ok
}

// Judge は設計書 §3.2 の判定。通れば空文字列、断るときは理由の語を返す。
// owner と repo はここで小文字に揃え、名前の形に合わないもの (".git" 付きを含む) は bad-args で断る。
// 呼び出し側が揃え忘れても、repo の絞り込みと表の repo の断りが外れないようにするため。
// policyRepo ("owner/name"、小文字) への書き込みは表の中身に関係なく断る (§3.8)。
func (p *Policy) Judge(from, op, owner, repo, policyRepo string) string {
	m, ok := p.members[from]
	if !ok {
		return reasonNoRole
	}
	owner, repo, ok = splitRepo(owner + "/" + repo)
	if !ok {
		return reasonBadArgs
	}
	if !p.owners[owner] || !slices.Contains(m.owners, owner) {
		return reasonOwnerNotAllowed
	}
	if !slices.Contains(p.roles[m.role], op) {
		return reasonOpNotInRole
	}
	full := owner + "/" + repo
	if full == policyRepo {
		return reasonOpNotInRepo
	}
	if ops, narrowed := p.repos[full]; narrowed && !slices.Contains(ops, op) {
		return reasonOpNotInRepo
	}
	return ""
}
