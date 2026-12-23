package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The GH field round-trips through parse/serialize, with and
// without an S-Score, and existing lines without GH stay untouched.
func TestGHFieldRoundTrip(t *testing.T) {
	for _, line := range []string{
		"#1 [open] 緊急性:高 S:7.0 GH:42 | dynabookで実機検証",
		"#2 [closed] 緊急性:低 GH:3 | スコアなしでもGHは付く",
		"#3 [open] 緊急性:無 | どちらもなし",
	} {
		entries := parse(line + "\n")
		if len(entries) != 1 || !entries[0].isIssue {
			t.Fatalf("parse %q: %+v", line, entries)
		}
		if got := serialize(entries); got != line+"\n" {
			t.Fatalf("round trip: got %q want %q", got, line+"\n")
		}
	}
	entries := parse("#1 [open] 緊急性:高 S:7.0 GH:42 | x\n")
	if entries[0].gh != 42 {
		t.Fatalf("gh = %d, want 42", entries[0].gh)
	}
}

// setGH writes the number back into the board line.
func TestSetGH(t *testing.T) {
	board := filepath.Join(t.TempDir(), "issues.eee")
	if _, _, err := addIssue(board, "a", "低", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := addIssue(board, "b", "低", nil, nil); err != nil {
		t.Fatal(err)
	}
	found, err := setGH(board, 2, 99)
	if err != nil || !found {
		t.Fatalf("setGH: found=%v err=%v", found, err)
	}
	b, _ := os.ReadFile(board)
	if !strings.Contains(string(b), "#2 [open] 緊急性:低 GH:99 | b") {
		t.Fatalf("after setGH: %q", string(b))
	}
	found, _ = setGH(board, 42, 1)
	if found {
		t.Fatal("setGH on a missing number must report found=false")
	}
}

// A re-setup must not wipe the guild's GitHub repository link.
func TestSetupGuildPreservesGitHubRepo(t *testing.T) {
	oldCfg, oldBoards := cfg, boardsDir
	defer func() { cfg, boardsDir = oldCfg, oldBoards }()
	boardsDir = t.TempDir()
	cfg = loadConfig(filepath.Join(t.TempDir(), "guilds.json"))
	if err := cfg.put("g1", guildSettings{ChannelID: "c0", BoardPath: filepath.Join(boardsDir, "g1.eee"), GitHubRepo: "nekomimi0128/34OS"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := setupGuild("g1", "c1"); err != nil {
		t.Fatal(err)
	}
	st, ok := cfg.get("g1")
	if !ok {
		t.Fatal("settings lost")
	}
	if st.ChannelID != "c1" {
		t.Fatalf("channel = %q, want c1", st.ChannelID)
	}
	if st.GitHubRepo != "nekomimi0128/34OS" {
		t.Fatalf("github repo wiped by setup: %q", st.GitHubRepo)
	}
}

// parseRepoRef accepts only owner/repo shapes.
func TestParseRepoRef(t *testing.T) {
	if o, r, ok := parseRepoRef("nekomimi0128/34OS"); !ok || o != "nekomimi0128" || r != "34OS" {
		t.Fatalf("valid ref rejected: %q %q %v", o, r, ok)
	}
	for _, bad := range []string{"", "noslash", "a/b/c", "/repo", "owner/", "a b/c", "a/b c"} {
		if _, _, ok := parseRepoRef(bad); ok {
			t.Fatalf("invalid ref accepted: %q", bad)
		}
	}
}

// The app JWT is a valid RS256 token signed by the client key.
func TestGHClientJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := &ghClient{appID: 6056441, key: key}
	tok, err := c.jwt()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Iss int64 `json:"iss"`
		Exp int64 `json:"exp"`
		Iat int64 `json:"iat"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != 6056441 || claims.Exp <= claims.Iat {
		t.Fatalf("claims: %+v", claims)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
}
