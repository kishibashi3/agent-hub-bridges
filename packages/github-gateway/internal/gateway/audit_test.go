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

func TestAuditRejectsBadUpdates(t *testing.T) {
	a, _ := openTestAudit(t)
	now := stamp(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	for _, id := range []string{"m1", "queued"} {
		if err := a.insert(row{msgID: id, from: "@x", receivedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.start("m1", "impl", "sha", "pat:k", "scope", now); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{stateQueued, stateRunning, "", "bogus"} {
		if err := a.finish("m1", result{state: state}, "r", now); err == nil {
			t.Errorf("finish accepted state %q", state)
		}
	}
	if r, err := a.get("m1"); err != nil || r.state != stateRunning || r.reply != "" {
		t.Errorf("row = %+v, %v", r, err)
	}
	for name, err := range map[string]error{
		"deny":              a.deny("none", reasonNoRole, "", "sha", "r", now),
		"start":             a.start("none", "impl", "sha", "pat:k", "scope", now),
		"finish":            a.finish("none", result{state: stateDone}, "r", now),
		"allowWithoutWrite": a.allowWithoutWrite("none", "impl", "sha", "r", now),
		"replied":           a.replied("none", now),
		"replied, no reply": a.replied("queued", now),
		"allow running":     a.allowWithoutWrite("m1", "impl", "sha", "r", now),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := a.allowWithoutWrite("queued", "impl", "sha", "pong", now); err != nil {
		t.Fatal(err)
	}
	if r, err := a.get("queued"); err != nil || r.state != stateDone || r.decision != decisionAllowed || r.reply != "pong" || r.repliedAt != "" {
		t.Errorf("row = %+v, %v", r, err)
	}
	if err := a.replied("queued", now); err != nil {
		t.Fatal(err)
	}
	if err := a.replied("queued", now); err == nil {
		t.Error("marked replied twice")
	}
}

func TestOpenAuditRefusesUnsafeFiles(t *testing.T) {
	for _, suffix := range []string{"", ".lock"} {
		for name, prepare := range map[string]func(t *testing.T, p string){
			"open mode": func(t *testing.T, p string) { write(t, p, "", 0o640) },
			"symlink": func(t *testing.T, p string) {
				target := filepath.Join(t.TempDir(), "target")
				write(t, target, "", 0o600)
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
			},
			"dangling symlink": func(t *testing.T, p string) {
				if err := os.Symlink(filepath.Join(t.TempDir(), "none"), p); err != nil {
					t.Fatal(err)
				}
			},
			"directory": func(t *testing.T, p string) {
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		} {
			path := filepath.Join(t.TempDir(), "audit.db")
			prepare(t, path+suffix)
			if a, err := OpenAudit(path); err == nil {
				a.Close()
				t.Errorf("audit.db%s, %s: opened", suffix, name)
			}
		}
	}
}

func TestOpenAuditWithoutDirectory(t *testing.T) {
	if a, err := OpenAudit(filepath.Join(t.TempDir(), "none", "audit.db")); err == nil {
		a.Close()
		t.Fatal("opened")
	}
}

func TestQueuedBefore(t *testing.T) {
	a, _ := openTestAudit(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for id, at := range map[string]time.Time{"old": now.Add(-time.Hour), "new": now, "closed": now.Add(-time.Hour)} {
		if err := a.insert(row{msgID: id, from: "@bridges-impl", receivedAt: stamp(at)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.deny("closed", reasonNoRole, "", "sha", "r", stamp(now)); err != nil {
		t.Fatal(err)
	}
	got, err := a.queuedBefore(now.Add(-30 * time.Minute))
	if err != nil || !slices.Equal(got, []string{"old"}) {
		t.Errorf("got %v, %v", got, err)
	}
}
