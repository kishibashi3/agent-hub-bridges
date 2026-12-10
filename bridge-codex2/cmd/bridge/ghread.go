// ghread.go — --gh-read-token-file: 内側のプロセスの GitHub 認証を、読み取り専用の鍵だけにする (#545 R1-b)
//
// 設計: docs/design-github-gateway.md §3.6「読み取り」・§10.1。
//
// flag が on のとき、spawn ごとに次をする:
//  1. 鍵ファイルを読む (mode は 0600 ちょうど。違えば読まない)
//  2. env から GH_TOKEN / GITHUB_TOKEN を消し、GH_TOKEN=<鍵の値> を入れる
//  3. GH_CONFIG_DIR を bridge の状態 dir の下の空の dir にする (hosts.yml を置かない)。
//     共有の ~/.config/gh/hosts.yml (書き込みの token) に gh から届かなくなる
//
// 鍵ファイルが読めないときは書き込みの token に戻らない: GH_TOKEN を入れず、GH_CONFIG_DIR は
// 空の dir のまま spawn し、ERROR をログに出す。gh は未認証になり、読み取りの失敗として見える。
// 値はログに出さない (sha256 の先頭 8 桁のみ)。
//
// bridge-claude2/cmd/bridge/ghread.go と同じ内容 (両 module で共有する package が無いため複製している)。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// ghReadKeyMode は鍵ファイルに要求する mode。
const ghReadKeyMode os.FileMode = 0o600

// ghAppEnvs は IAT モード (GitHub App) を有効にする env。flag との同時指定を断る判定に使う。
var ghAppEnvs = []string{"GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_INSTALLATION_ID"}

// validateGHReadFlag は起動時に --gh-read-token-file の値を検査する。"" (off) は常に通る。
// IAT と同時指定は、どちらの GH_TOKEN を入れるかが曖昧になるので起動しない。
// 鍵ファイルの有無はここでは見ない (spawn ごとに読む。無ければ書き込みに戻らず未認証で動く)。
func validateGHReadFlag(tokenFile string, getenv func(string) string) error {
	if tokenFile == "" {
		return nil
	}
	if !filepath.IsAbs(tokenFile) {
		return fmt.Errorf("--gh-read-token-file %q: must be an absolute path", tokenFile)
	}
	for _, k := range ghAppEnvs {
		if getenv(k) != "" {
			return fmt.Errorf("--gh-read-token-file cannot be used with GitHub App IAT mode (%s is set): "+
				"unset GITHUB_APP_* or drop the flag", k)
		}
	}
	return nil
}

// readGHReadToken は鍵ファイルから値を読む。mode が 0600 でない・通常のファイルでない・空のときはエラー。
func readGHReadToken(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if perm := fi.Mode().Perm(); perm != ghReadKeyMode {
		return "", fmt.Errorf("mode is %04o, want %04o", perm, ghReadKeyMode)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("empty")
	}
	return tok, nil
}

// applyGHRead は env に読み取り専用の認証を適用した新しいスライスを返す。
// tokenFile が "" (off) のときは env をそのまま返す (何も変えない)。
func applyGHRead(env []string, tokenFile, configDir string) []string {
	if tokenFile == "" {
		return env
	}
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR":
			continue
		}
		out = append(out, kv)
	}
	// 空の dir を用意する。作れなくても GH_CONFIG_DIR は入れる (共有の hosts.yml に戻さない)。
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		slog.Error("runner: gh-read config dir 作成失敗 (gh は未認証になる)", "dir", configDir, "err", err)
	} else if err := os.Remove(filepath.Join(configDir, "hosts.yml")); err == nil {
		slog.Warn("runner: gh-read config dir に残っていた hosts.yml を消した", "dir", configDir)
	} else if !os.IsNotExist(err) {
		// 消せない hosts.yml が残ると、鍵が読めないときに gh がそれ (書き込みの token かもしれない) を使う
		slog.Error("runner: gh-read config dir の hosts.yml を消せない (gh が使う恐れ)", "dir", configDir, "err", err)
	}
	out = append(out, "GH_CONFIG_DIR="+configDir)

	tok, err := readGHReadToken(tokenFile)
	if err != nil {
		slog.Error("runner: gh-read 鍵を読めない。書き込みの token には戻さず、GH_TOKEN なしで spawn する",
			"gh_read", "on", "key_file", tokenFile, "err", err)
		return out
	}
	sum := sha256.Sum256([]byte(tok))
	slog.Info("runner: gh-read", "gh_read", "on", "key_file", tokenFile, "key_sha256", hex.EncodeToString(sum[:])[:8])
	return append(out, "GH_TOKEN="+tok)
}
