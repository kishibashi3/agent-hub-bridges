package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openTestAudit(t *testing.T) (*Audit, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.db")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, path
}

func TestSecondProcessCannotOpenAudit(t *testing.T) {
	_, path := openTestAudit(t)
	if a, err := OpenAudit(path); err == nil {
		a.Close()
		t.Fatal("second open succeeded")
	}
}

func TestAuditFileMode(t *testing.T) {
	_, path := openTestAudit(t)
	for _, p := range []string{path, path + ".lock"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			t.Errorf("%s: mode = %o", p, mode)
		}
	}
}

func TestAuditTransitions(t *testing.T) {
	a, path := openTestAudit(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	in := row{msgID: "m1", from: "@bridges-impl", receivedAt: stamp(now), op: opIssueComment}
	if err := a.insert(in); err != nil {
		t.Fatal(err)
	}
	if err := a.finish("m1", result{state: stateDone}, "r", stamp(now)); err == nil {
		t.Error("finished a row that was not started")
	}
	if err := a.start("m1", "impl", "sha", "pat:k", "scope", stamp(now)); err != nil {
		t.Fatal(err)
	}
	if err := a.start("m1", "impl", "sha", "pat:k", "scope", stamp(now)); err == nil {
		t.Error("started twice")
	}
	if err := a.deny("m1", reasonNoRole, "", "sha", "r", stamp(now)); err == nil {
		t.Error("denied a running row")
	}
	// 同じ msg_id の再配送は行を巻き戻さない
	if err := a.insert(in); err != nil {
		t.Fatal(err)
	}

	// running のまま閉じて開き直すと、行は running で残っている
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if ids, err := a.running(); err != nil || !slices.Equal(ids, []string{"m1"}) {
		t.Fatalf("running = %v, %v", ids, err)
	}
	if err := a.finish("m1", result{state: stateUnknown, detail: "d"}, "reply", stamp(now)); err != nil {
		t.Fatal(err)
	}
	r, err := a.get("m1")
	if err != nil || r.state != stateUnknown || r.decision != decisionAllowed || r.keyID != "pat:k" || r.reply != "reply" {
		t.Errorf("row = %+v, %v", r, err)
	}
}

func TestAuditPendingReplies(t *testing.T) {
	a, _ := openTestAudit(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		id, reply string
		finished  time.Time
	}{
		{"old", "r", now.Add(-replyGiveUp - time.Second)},
		{"silent", "", now},
		{"sent", "r", now},
		{"later", "r", now},
		{"earlier", "r", now.Add(-time.Minute)},
	} {
		if err := a.insert(row{msgID: tc.id, from: "@x", receivedAt: stamp(tc.finished)}); err != nil {
			t.Fatal(err)
		}
		if err := a.deny(tc.id, reasonNoRole, "", "sha", tc.reply, stamp(tc.finished)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.replied("sent", stamp(now)); err != nil {
		t.Fatal(err)
	}
	if ids, err := a.pendingReplies(now); err != nil || !slices.Equal(ids, []string{"earlier", "later"}) {
		t.Errorf("pending = %v, %v", ids, err)
	}
}
