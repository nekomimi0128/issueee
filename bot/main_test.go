package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestParseRoundTrip(t *testing.T) {
	src := "Issues\n#1 [open] 緊急性:無 | one\n#2 [closed] 緊急性:高 S:7.5 | two | with pipe\nメモ行\n以上\n"
	entries := parse(src)
	if len(entries) != 5 {
		t.Fatalf("want 5 entries, got %d", len(entries))
	}
	if got := serialize(entries); got != src {
		t.Fatalf("round trip mismatch:\n got: %q\nwant: %q", got, src)
	}
	if entries[2].score == nil || *entries[2].score != 7.5 {
		t.Fatalf("score not parsed: %+v", entries[2])
	}
	if band(7.5) != "高" || band(0) != "なし" || band(9.3) != "致命的" {
		t.Fatal("band boundaries wrong")
	}
}

func TestAddIssueSeedsAndNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.eee")
	n, _, err := addIssue(path, "最初の課題", "低", nil, nil)
	if err != nil || n != 1 {
		t.Fatalf("add #1: n=%d err=%v", n, err)
	}
	n, _, err = addIssue(path, "次の課題", "低", nil, nil)
	if err != nil || n != 2 {
		t.Fatalf("add #2: n=%d err=%v", n, err)
	}
	b, _ := os.ReadFile(path)
	want := "Issues\n#1 [open] 緊急性:低 | 最初の課題\n#2 [open] 緊急性:低 | 次の課題\n以上\n"
	if string(b) != want {
		t.Fatalf("file mismatch:\n got: %q\nwant: %q", string(b), want)
	}
}

func TestAddIssueWithUrgencyAndScore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.eee")
	score := 7.5
	n, _, err := addIssue(path, "重大なバグ", "高", &score, nil)
	if err != nil || n != 1 {
		t.Fatalf("add: n=%d err=%v", n, err)
	}
	b, _ := os.ReadFile(path)
	want := "Issues\n#1 [open] 緊急性:高 S:7.5 | 重大なバグ\n以上\n"
	if string(b) != want {
		t.Fatalf("file mismatch:\n got: %q\nwant: %q", string(b), want)
	}
}

func TestSetStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.eee")
	if _, _, err := addIssue(path, "a", "低", nil, nil); err != nil {
		t.Fatal(err)
	}
	found, err := setStatus(path, 1, "closed")
	if err != nil || !found {
		t.Fatalf("close: found=%v err=%v", found, err)
	}
	issues, _ := openIssues(path)
	if len(issues) != 0 {
		t.Fatalf("want 0 open, got %d", len(issues))
	}
	found, _ = setStatus(path, 99, "closed")
	if found {
		t.Fatal("closed a nonexistent issue")
	}
	found, _ = setStatus(path, 1, "open")
	issues, _ = openIssues(path)
	if !found || len(issues) != 1 {
		t.Fatalf("reopen: found=%v open=%d", found, len(issues))
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "#1 [open] 緊急性:低 | a") {
		t.Fatalf("unexpected file: %q", string(b))
	}
}

func TestSetScore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.eee")
	if _, _, err := addIssue(path, "a", "低", nil, nil); err != nil {
		t.Fatal(err)
	}
	v := 9.3
	found, err := setScore(path, 1, &v)
	if err != nil || !found {
		t.Fatalf("set: found=%v err=%v", found, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "#1 [open] 緊急性:低 S:9.3 | a") {
		t.Fatalf("after set: %q", string(b))
	}
	found, err = setScore(path, 1, nil) // clear
	if err != nil || !found {
		t.Fatalf("clear: found=%v err=%v", found, err)
	}
	b, _ = os.ReadFile(path)
	if strings.Contains(string(b), "S:") {
		t.Fatalf("score should be cleared: %q", string(b))
	}
	found, _ = setScore(path, 99, &v)
	if found {
		t.Fatal("scored a nonexistent issue")
	}
}

func TestCountOpen(t *testing.T) {
	src := "Issues\n#1 [open] 緊急性:無 | one\n#2 [closed] 緊急性:高 S:7.5 | two\n#3 [open] 緊急性:低 | three\nメモ行\n#4 [closed] 緊急性:低 | four\n以上\n"
	if got := countOpen(parse(src)); got != 2 {
		t.Fatalf("want 2 open, got %d", got)
	}
	if got := countOpen(parse("Issues\n以上\n")); got != 0 {
		t.Fatalf("empty board: want 0, got %d", got)
	}
	if got := countOpen(nil); got != 0 {
		t.Fatalf("no entries: want 0, got %d", got)
	}
}

func TestFormatPresence(t *testing.T) {
	if got := formatPresence(4); got != "open 4件" {
		t.Fatalf("formatPresence(4): %q", got)
	}
	if got := formatPresence(0); got != "open 0件" {
		t.Fatalf("formatPresence(0): %q", got)
	}
}

func TestPresenceBoardPaths(t *testing.T) {
	dir := t.TempDir()
	boards := filepath.Join(dir, "boards")
	storeSeq := 0
	newStore := func() *configStore {
		storeSeq++
		return loadConfig(filepath.Join(dir, "guilds"+string(rune('a'+storeSeq))+".json"))
	}
	sameSet := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		set := map[string]bool{}
		for _, p := range got {
			set[p] = true
		}
		for _, p := range want {
			if !set[p] {
				return false
			}
		}
		return true
	}

	// Home guild configured -> only its board, even when other
	// guilds are configured too.
	c := newStore()
	if err := c.put("home", guildSettings{ChannelID: "c", BoardPath: "/srv/issues.eee"}); err != nil {
		t.Fatal(err)
	}
	if err := c.put("g2", guildSettings{ChannelID: "c2", BoardPath: "/srv/g2.eee"}); err != nil {
		t.Fatal(err)
	}
	if got := presenceBoardPaths(c, boards, "home"); !sameSet(got, []string{"/srv/issues.eee"}) {
		t.Fatalf("home configured: %q", got)
	}

	// Home guild configured without a board path -> its resolved
	// default path.
	c = newStore()
	if err := c.put("home", guildSettings{ChannelID: "c"}); err != nil {
		t.Fatal(err)
	}
	if got := presenceBoardPaths(c, boards, "home"); !sameSet(got, []string{filepath.Join(boards, "home.eee")}) {
		t.Fatalf("home default path: %q", got)
	}

	// Home guild not configured -> all configured guilds' boards.
	if got := presenceBoardPaths(c, boards, "elsewhere"); !sameSet(got, []string{filepath.Join(boards, "home.eee")}) {
		t.Fatalf("home missing: %q", got)
	}
	c = newStore()
	if err := c.put("g1", guildSettings{ChannelID: "c1", BoardPath: "/srv/g1.eee"}); err != nil {
		t.Fatal(err)
	}
	if err := c.put("g2", guildSettings{ChannelID: "c2"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"/srv/g1.eee", filepath.Join(boards, "g2.eee")}
	if got := presenceBoardPaths(c, boards, "home"); !sameSet(got, want) {
		t.Fatalf("sum across guilds: got %q want %q", got, want)
	}
	// An empty home guild ID also sums across all guilds.
	if got := presenceBoardPaths(c, boards, ""); !sameSet(got, want) {
		t.Fatalf("empty home guild: got %q want %q", got, want)
	}

	// Nothing configured -> nothing to count.
	c = newStore()
	if got := presenceBoardPaths(c, boards, "home"); len(got) != 0 {
		t.Fatalf("no guilds: %q", got)
	}
}

func TestPresenceOpenCount(t *testing.T) {
	dir := t.TempDir()
	boards := filepath.Join(dir, "boards")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	homeBoard := filepath.Join(dir, "issues.eee")
	write(homeBoard, "Issues\n#1 [open] 緊急性:低 | a\n#2 [closed] 緊急性:低 | b\n#3 [open] 緊急性:高 | c\n以上\n")
	otherBoard := filepath.Join(boards, "g2.eee")
	write(otherBoard, "Issues\n#1 [open] 緊急性:低 | x\n以上\n")

	// Home guild configured -> only the home board counts.
	c := loadConfig(filepath.Join(dir, "guilds.json"))
	if err := c.put("home", guildSettings{ChannelID: "c", BoardPath: homeBoard}); err != nil {
		t.Fatal(err)
	}
	if err := c.put("g2", guildSettings{ChannelID: "c2", BoardPath: otherBoard}); err != nil {
		t.Fatal(err)
	}
	if got := presenceOpenCount(c, boards, "home"); got != 2 {
		t.Fatalf("home only: want 2, got %d", got)
	}
	// Home guild not configured -> sum across all guilds.
	if got := presenceOpenCount(c, boards, "missing"); got != 3 {
		t.Fatalf("sum: want 3, got %d", got)
	}

	// Home board file missing -> 0.
	c2 := loadConfig(filepath.Join(dir, "guilds2.json"))
	if err := c2.put("home", guildSettings{ChannelID: "c", BoardPath: filepath.Join(dir, "nope.eee")}); err != nil {
		t.Fatal(err)
	}
	if got := presenceOpenCount(c2, boards, "home"); got != 0 {
		t.Fatalf("missing board: want 0, got %d", got)
	}
}

func TestMsgMapRoundTrip(t *testing.T) {
	board := filepath.Join(t.TempDir(), "issues.eee")
	m := loadMsgMap(board)
	if _, ok := m.get(1); ok {
		t.Fatal("empty map should have no entries")
	}
	if err := m.set(1, messageRef{ChannelID: "c1", MessageID: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := m.set(2, messageRef{ChannelID: "c1", MessageID: "m2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(board + ".msgmap.json"); err != nil {
		t.Fatalf("sidecar not written: %v", err)
	}
	m2 := loadMsgMap(board)
	if ref, ok := m2.get(1); !ok || ref != (messageRef{ChannelID: "c1", MessageID: "m1"}) {
		t.Fatalf("entry 1 after reload: %+v ok=%v", ref, ok)
	}
	if ref, ok := m2.get(2); !ok || ref != (messageRef{ChannelID: "c1", MessageID: "m2"}) {
		t.Fatalf("entry 2 after reload: %+v ok=%v", ref, ok)
	}
	if _, ok := m2.get(99); ok {
		t.Fatal("nonexistent entry reported present")
	}
}

func TestMsgMapOverwrite(t *testing.T) {
	board := filepath.Join(t.TempDir(), "issues.eee")
	m := loadMsgMap(board)
	if err := m.set(1, messageRef{ChannelID: "c1", MessageID: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := m.set(1, messageRef{ChannelID: "c2", MessageID: "new"}); err != nil {
		t.Fatal(err)
	}
	m2 := loadMsgMap(board)
	if ref, ok := m2.get(1); !ok || ref.MessageID != "new" || ref.ChannelID != "c2" {
		t.Fatalf("latest filing should win: %+v ok=%v", ref, ok)
	}
}

func TestMsgMapMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	board := filepath.Join(dir, "issues.eee")

	// Missing sidecar: empty map, no error, set still works.
	m := loadMsgMap(board)
	if _, ok := m.get(1); ok {
		t.Fatal("missing file should give an empty map")
	}

	// Corrupt sidecar: must not crash, starts empty, and recovers on
	// the next set (the file becomes valid JSON again).
	if err := os.WriteFile(board+".msgmap.json", []byte("{{{ not json"), 0644); err != nil {
		t.Fatal(err)
	}
	m = loadMsgMap(board)
	if _, ok := m.get(1); ok {
		t.Fatal("corrupt file should give an empty map")
	}
	if err := m.set(3, messageRef{ChannelID: "c9", MessageID: "m9"}); err != nil {
		t.Fatal(err)
	}
	m2 := loadMsgMap(board)
	if ref, ok := m2.get(3); !ok || ref.MessageID != "m9" {
		t.Fatalf("after corrupt recovery: %+v ok=%v", ref, ok)
	}
}

func TestExtractNotations(t *testing.T) {
	cases := []struct {
		in         string
		wantText   string
		wantUrg    string
		wantUrgSet bool
		wantScore  *float64
	}{
		{"ただの課題", "ただの課題", "低", false, nil},
		{"バグ S:7.5", "バグ", "低", false, float64p(7.5)},
		{"バグ S：7.5 直して", "バグ 直して", "低", false, float64p(7.5)},
		{"S:0 様子見", "様子見", "低", false, float64p(0)},
		{"バグ S:10", "バグ", "低", false, float64p(10)},
		{"バグ S:99", "バグ S:99", "低", false, nil}, // 範囲外はそのまま残す
		{"バグ S:-1", "バグ S:-1", "低", false, nil}, // 記法として成立しない
		{"PS:5の互換", "PS:5の互換", "低", false, nil}, // 英字に密着した S: は記法ではない
		{"バグ 緊急性:高", "バグ", "高", true, nil},
		{"バグ 緊急性：無", "バグ", "無", true, nil},
		{"バグ 緊急性:低", "バグ", "低", true, nil},
		{"バグ 緊急性:高 S:7.5", "バグ", "高", true, float64p(7.5)},
		{"S:7.5 緊急性:高 バグ", "バグ", "高", true, float64p(7.5)},
		{"S:7.5", "S:7.5", "低", false, nil}, // 抜くと本文が消える場合は丸ごと残す
	}
	for _, c := range cases {
		text, urg, urgSet, score, _ := extractNotations(c.in)
		if text != c.wantText || urg != c.wantUrg || urgSet != c.wantUrgSet {
			t.Errorf("extractNotations(%q) = (%q, %q, %v), want (%q, %q, %v)",
				c.in, text, urg, urgSet, c.wantText, c.wantUrg, c.wantUrgSet)
		}
		if (score == nil) != (c.wantScore == nil) || (score != nil && *score != *c.wantScore) {
			t.Errorf("extractNotations(%q) score = %v, want %v", c.in, score, c.wantScore)
		}
	}
}

func TestReplyFormatting(t *testing.T) {
	if got := formatAdded(3, "低", false, nil, nil); got != "#3 として起票しました" {
		t.Fatalf("formatAdded plain: %q", got)
	}
	if got := formatAdded(3, "高", true, float64p(7.5), nil); got != "#3 として起票しました（緊急性:高 S:7.5）" {
		t.Fatalf("formatAdded both: %q", got)
	}
	if got := formatAdded(3, "低", false, float64p(7.5), nil); got != "#3 として起票しました（S:7.5）" {
		t.Fatalf("formatAdded score only: %q", got)
	}
	if got := formatAdded(3, "無", true, nil, nil); got != "#3 として起票しました（緊急性:無）" {
		t.Fatalf("formatAdded urgency only: %q", got)
	}
	if got := formatScoreChanged(3, float64p(7.5), true); got != "#3 のS-Scoreを7.5にしました" {
		t.Fatalf("formatScoreChanged set: %q", got)
	}
	if got := formatScoreChanged(3, nil, true); got != "#3 のS-Scoreを外しました" {
		t.Fatalf("formatScoreChanged clear: %q", got)
	}
	if got := formatScoreChanged(99, float64p(7.5), false); got != "#99 は見つかりませんでした" {
		t.Fatalf("formatScoreChanged not found: %q", got)
	}
	if got := formatStatusChanged(3, "closed", true); got != "#3 をclosedにしました" {
		t.Fatalf("formatStatusChanged closed: %q", got)
	}
	if got := formatStatusChanged(3, "open", true); got != "#3 をopenにしました" {
		t.Fatalf("formatStatusChanged open: %q", got)
	}
	if got := formatStatusChanged(99, "closed", false); got != "#99 は見つかりませんでした" {
		t.Fatalf("formatStatusChanged not found: %q", got)
	}
	if got := flatten(" a\nb\r\nc "); got != "a b c" {
		t.Fatalf("flatten: %q", got)
	}
}

func TestFormatList(t *testing.T) {
	if got := formatList(nil); len(got) != 1 || got[0] != "openな課題はありません" {
		t.Fatalf("empty list: %q", got)
	}
	score := 7.5
	issues := []entry{
		{isIssue: true, num: 1, status: "open", urgency: "低", text: "one"},
		{isIssue: true, num: 2, status: "open", urgency: "高", score: &score, text: "two"},
	}
	got := formatList(issues)
	want := "#1 緊急性:低 | one\n#2 緊急性:高 S:7.5(高) | two"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("list mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestChunkLines(t *testing.T) {
	line := strings.Repeat("あ", 1000) // 1000 runes per line
	chunks := chunkLines([]string{line, line, line})
	if len(chunks) != 3 {
		t.Fatalf("want 3 chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if len([]rune(c)) > 1900 {
			t.Fatalf("chunk too long: %d runes", len([]rune(c)))
		}
	}
	if got := chunkLines([]string{"a", "b"}); len(got) != 1 || got[0] != "a\nb" {
		t.Fatalf("short lines should join: %q", got)
	}
	if got := chunkLines(nil); len(got) != 0 {
		t.Fatalf("no lines -> no chunks, got %q", got)
	}
}

func TestConfigStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guilds.json")
	c := loadConfig(path)
	if _, ok := c.get("g1"); ok {
		t.Fatal("empty config should have no guilds")
	}
	if err := c.put("g1", guildSettings{ChannelID: "c1", BoardPath: "/tmp/b1.eee"}); err != nil {
		t.Fatal(err)
	}
	if err := c.put("g2", guildSettings{ChannelID: "c2", BoardPath: "/tmp/b2.eee"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	c2 := loadConfig(path)
	if s, ok := c2.get("g1"); !ok || s != (guildSettings{ChannelID: "c1", BoardPath: "/tmp/b1.eee"}) {
		t.Fatalf("g1 after reload: %+v ok=%v", s, ok)
	}
	if s, ok := c2.get("g2"); !ok || s.ChannelID != "c2" || s.BoardPath != "/tmp/b2.eee" {
		t.Fatalf("g2 after reload: %+v ok=%v", s, ok)
	}
	if _, ok := c2.get("nope"); ok {
		t.Fatal("nonexistent guild reported present")
	}
}

func TestConfigStoreMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "guilds.json")

	// Missing file: empty store, put still works.
	c := loadConfig(path)
	if _, ok := c.get("g1"); ok {
		t.Fatal("missing file should give an empty store")
	}

	// Corrupt file: must not crash, starts empty, and recovers on
	// the next put (the file becomes valid JSON again).
	if err := os.WriteFile(path, []byte("## not json ##"), 0644); err != nil {
		t.Fatal(err)
	}
	c = loadConfig(path)
	if _, ok := c.get("g1"); ok {
		t.Fatal("corrupt file should give an empty store")
	}
	if err := c.put("g1", guildSettings{ChannelID: "c1", BoardPath: "b.eee"}); err != nil {
		t.Fatal(err)
	}
	c2 := loadConfig(path)
	if s, ok := c2.get("g1"); !ok || s.ChannelID != "c1" {
		t.Fatalf("after corrupt recovery: %+v ok=%v", s, ok)
	}
}

func TestSeedHomeGuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guilds.json")

	// Seeds an empty store with the exact env values.
	c := loadConfig(path)
	if !seedHomeGuild(c, "home", "chan-home", "/srv/issues.eee") {
		t.Fatal("should seed an empty store")
	}
	if s, ok := c.get("home"); !ok || s.ChannelID != "chan-home" || s.BoardPath != "/srv/issues.eee" {
		t.Fatalf("seeded entry: %+v ok=%v", s, ok)
	}

	// Never overwrites an existing entry (a later /setup wins).
	c2 := loadConfig(path)
	if err := c2.put("home", guildSettings{ChannelID: "chan-new", BoardPath: "/srv/other.eee"}); err != nil {
		t.Fatal(err)
	}
	if seedHomeGuild(c2, "home", "chan-home", "/srv/issues.eee") {
		t.Fatal("must not seed over an existing entry")
	}
	if s, _ := c2.get("home"); s.ChannelID != "chan-new" || s.BoardPath != "/srv/other.eee" {
		t.Fatalf("existing entry was overwritten: %+v", s)
	}

	// No guild ID -> no seeding.
	c3 := loadConfig(path)
	if seedHomeGuild(c3, "", "chan", "board.eee") {
		t.Fatal("empty guild ID must not seed")
	}
}

func TestBoardPathFor(t *testing.T) {
	c := loadConfig(filepath.Join(t.TempDir(), "guilds.json"))
	dir := filepath.Join("base", "boards")

	// No entry at all -> default under the boards dir.
	if got := boardPathFor(c, dir, "g1"); got != filepath.Join(dir, "g1.eee") {
		t.Fatalf("no entry: %q", got)
	}
	// Entry with a configured path -> that exact path (the home
	// guild migration case: the existing file must not move).
	if err := c.put("home", guildSettings{ChannelID: "c", BoardPath: "/srv/issues.eee"}); err != nil {
		t.Fatal(err)
	}
	if got := boardPathFor(c, dir, "home"); got != "/srv/issues.eee" {
		t.Fatalf("configured path: %q", got)
	}
	// Entry without a board path -> default.
	if err := c.put("g2", guildSettings{ChannelID: "c2"}); err != nil {
		t.Fatal(err)
	}
	if got := boardPathFor(c, dir, "g2"); got != filepath.Join(dir, "g2.eee") {
		t.Fatalf("empty board path: %q", got)
	}
}

func TestHasAdministrator(t *testing.T) {
	manage := int64(discordgo.PermissionManageChannels)
	admin := int64(discordgo.PermissionAdministrator)
	cases := []struct {
		perms int64
		want  bool
	}{
		{0, false},
		{admin, true},
		{manage, false}, // チャンネルの管理だけでは不可（管理者のみ）
		{manage | admin, true},
		{int64(discordgo.PermissionSendMessages), false},
		{int64(discordgo.PermissionViewChannel), false},
	}
	for _, c := range cases {
		if got := hasAdministrator(c.perms); got != c.want {
			t.Errorf("hasAdministrator(%d) = %v, want %v", c.perms, got, c.want)
		}
	}
}

func TestFormatSetup(t *testing.T) {
	if got := formatSetup("c1", "", "boards/g1.eee"); !strings.Contains(got, "監視チャンネルに設定しました") || !strings.Contains(got, "boards/g1.eee") {
		t.Fatalf("new setup: %q", got)
	}
	if got := formatSetup("c1", "c1", "b.eee"); !strings.Contains(got, "すでに監視チャンネルです") {
		t.Fatalf("same channel: %q", got)
	}
	if got := formatSetup("c2", "c1", "b.eee"); !strings.Contains(got, "<#c1>") || !strings.Contains(got, "移しました") {
		t.Fatalf("moved: %q", got)
	}
}

// TestGuildSetupFlow exercises the store-level flow behind /setup
// and /unwatch against the real globals: setup resolves the guild,
// unwatch un-resolves it but keeps the board.
func TestGuildSetupFlow(t *testing.T) {
	dir := t.TempDir()
	oldCfg, oldBoards := cfg, boardsDir
	cfg = loadConfig(filepath.Join(dir, "guilds.json"))
	boardsDir = filepath.Join(dir, "boards")
	defer func() { cfg, boardsDir = oldCfg, oldBoards }()

	if _, ok := resolveGuild("g1"); ok {
		t.Fatal("unconfigured guild must not resolve")
	}
	board, prev, err := setupGuild("g1", "chan-1")
	if err != nil {
		t.Fatal(err)
	}
	if prev != "" {
		t.Fatalf("first setup should have no previous channel, got %q", prev)
	}
	if board != filepath.Join(boardsDir, "g1.eee") {
		t.Fatalf("board path: %q", board)
	}
	if _, err := os.Stat(board); err != nil {
		t.Fatalf("board file not ensured: %v", err)
	}
	st, ok := resolveGuild("g1")
	if !ok || st.ChannelID != "chan-1" || st.BoardPath != board {
		t.Fatalf("after setup: %+v ok=%v", st, ok)
	}

	// Moving the watched channel keeps the same board.
	board2, prev2, err := setupGuild("g1", "chan-2")
	if err != nil || board2 != board || prev2 != "chan-1" {
		t.Fatalf("move: board=%q prev=%q err=%v", board2, prev2, err)
	}

	cleared, err := unwatchGuild("g1")
	if err != nil || !cleared {
		t.Fatalf("unwatch: cleared=%v err=%v", cleared, err)
	}
	if _, ok := resolveGuild("g1"); ok {
		t.Fatal("guild must not resolve after unwatch")
	}
	if s, _ := cfg.get("g1"); s.BoardPath != board {
		t.Fatalf("board path must survive unwatch: %+v", s)
	}
	cleared, err = unwatchGuild("g1")
	if err != nil || cleared {
		t.Fatalf("second unwatch: cleared=%v err=%v", cleared, err)
	}
}

func TestCloneChannelData(t *testing.T) {
	ch := &discordgo.Channel{
		Name:     "issueee",
		Type:     discordgo.ChannelTypeGuildText,
		Topic:    "課題置き場",
		Position: 3,
		ParentID: "cat-1",
		NSFW:     true,
		PermissionOverwrites: []*discordgo.PermissionOverwrite{
			{ID: "role-1", Type: discordgo.PermissionOverwriteTypeRole, Allow: 1024},
		},
		RateLimitPerUser: 5,
	}
	d := cloneChannelData(ch)
	if d.Name != ch.Name || d.Type != ch.Type || d.Topic != ch.Topic ||
		d.Position != ch.Position || d.ParentID != ch.ParentID ||
		d.NSFW != ch.NSFW || d.RateLimitPerUser != ch.RateLimitPerUser {
		t.Fatalf("clone mismatch: %+v", d)
	}
	if len(d.PermissionOverwrites) != 1 || d.PermissionOverwrites[0].ID != "role-1" {
		t.Fatalf("overwrites not cloned: %+v", d.PermissionOverwrites)
	}
}

func TestPresenceActivity(t *testing.T) {
	since := time.Unix(1700000000, 0)
	a := presenceActivity(3, "app-1", since)
	if a.Name != "IssuEEE" || a.State != "open 3件" || a.ApplicationID != "app-1" {
		t.Fatalf("activity mismatch: %+v", a)
	}
	if a.Timestamps.StartTimestamp != since.UnixMilli() {
		t.Fatalf("timestamp mismatch: %+v", a.Timestamps)
	}
	if a.Assets.LargeImageID != "logo" || a.Assets.LargeText != "IssuEEE" {
		t.Fatalf("assets mismatch: %+v", a.Assets)
	}
}

func TestTagsRoundTripAndSearch(t *testing.T) {
	src := "Issues\n#1 [open] 緊急性:無 | 旧形式の課題\n#2 [open] 緊急性:高 S:7.5 GH:42 タグ:バグ,Wi-Fi | Wi-Fiが繋がらない\n#3 [closed] 緊急性:低 タグ:メモ | 音が出ない\n以上\n"
	entries := parse(src)
	if got := serialize(entries); got != src {
		t.Fatalf("round trip mismatch:\n got: %q\nwant: %q", got, src)
	}
	if len(entries[2].tags) != 2 || entries[2].tags[0] != "バグ" || entries[2].tags[1] != "Wi-Fi" {
		t.Fatalf("tags not parsed: %+v", entries[2])
	}
	// 検索: 本文・タグ・番号、AND
	if !matchQuery(entries[2], "wi-fi バグ") || !matchQuery(entries[2], "#2") {
		t.Fatal("matchQuery should hit text/tags/number")
	}
	if matchQuery(entries[2], "wi-fi 音") {
		t.Fatal("matchQuery AND should miss")
	}
	path := filepath.Join(t.TempDir(), "issues.eee")
	if err := os.WriteFile(path, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	hits, err := searchIssues(path, "", "メモ")
	if err != nil || len(hits) != 1 || hits[0].num != 3 {
		t.Fatalf("tag search: hits=%+v err=%v", hits, err)
	}
	hits, err = searchIssues(path, "繋がらない", "")
	if err != nil || len(hits) != 1 || hits[0].num != 2 {
		t.Fatalf("text search: hits=%+v err=%v", hits, err)
	}
}

func TestDuplicateDetection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issues.eee")
	if _, dups, err := addIssue(path, "Wi-Fiが繋がらない", "高", nil, []string{"バグ"}); err != nil || len(dups) != 0 {
		t.Fatalf("first add: dups=%v err=%v", dups, err)
	}
	_, dups, err := addIssue(path, "Wi-Fiが繋がらない！", "低", nil, nil)
	if err != nil || len(dups) != 1 || dups[0].entry.num != 1 || dups[0].score < 0.9 {
		t.Fatalf("similar add should warn: dups=%+v err=%v", dups, err)
	}
	if w := formatDupWarning(dups); !strings.Contains(w, "重複検知") || !strings.Contains(w, "#1") {
		t.Fatalf("warning text: %q", w)
	}
	_, dups, err = addIssue(path, "画面が真っ暗になる", "低", nil, nil)
	if err != nil || len(dups) != 0 {
		t.Fatalf("unrelated add should not warn: dups=%+v err=%v", dups, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "タグ:バグ | Wi-Fiが繋がらない") {
		t.Fatalf("tags not written: %q", string(b))
	}
}

func TestExtractTagsNotation(t *testing.T) {
	text, _, _, _, tags := extractNotations("音が出ない タグ:バグ,音声")
	if text != "音が出ない" || len(tags) != 2 || tags[0] != "バグ" || tags[1] != "音声" {
		t.Fatalf("extract tags: text=%q tags=%v", text, tags)
	}
}

func TestParseMuseCommand(t *testing.T) {
	action, reason, ok := parseMuseCommand("!issueee close 解決を確認した")
	if !ok || action != "close" || reason != "解決を確認した" {
		t.Fatalf("close with reason: action=%q reason=%q ok=%v", action, reason, ok)
	}
	action, reason, ok = parseMuseCommand("!issueee open")
	if !ok || action != "open" || reason != "" {
		t.Fatalf("open without reason: action=%q reason=%q ok=%v", action, reason, ok)
	}
	for _, bad := range []string{
		"!issueee", "!issueee delete 1", "issueee close", "close",
		"起票ありがとう。Museに伝えたよ。", "!issueeeclose",
	} {
		if _, _, ok := parseMuseCommand(bad); ok {
			t.Fatalf("should not parse as command: %q", bad)
		}
	}
	// 理由は1行に潰して上限で切る
	_, reason, ok = parseMuseCommand("!issueee close a\nb " + strings.Repeat("あ", 300))
	if !ok || strings.Contains(reason, "\n") || len([]rune(reason)) > 200 {
		t.Fatalf("reason flatten/cap: %q", reason)
	}
}

func TestMsgMapFindByThread(t *testing.T) {
	m := &msgMap{refs: map[int]messageRef{
		1: {ChannelID: "c1", MessageID: "m1"},
		2: {ChannelID: "c1", MessageID: "m2", ThreadID: "m2"},
	}}
	if num, ok := m.findByThread("m2"); !ok || num != 2 {
		t.Fatalf("findByThread m2: num=%d ok=%v", num, ok)
	}
	if _, ok := m.findByThread("m1"); ok {
		t.Fatal("threadなしの課題は引けないはず")
	}
	if _, ok := m.findByThread("unknown"); ok {
		t.Fatal("未知のスレッドは引けないはず")
	}
}

func TestLinkageMessages(t *testing.T) {
	handoff := issueHandoffMessage(4)
	for _, want := range []string{
		"起票を受け付けました。Muse AIへ連携いたします。",
		`"event": "issue.filed"`,
		`"issue": "#4"`,
		`"status": "open"`,
	} {
		if !strings.Contains(handoff, want) {
			t.Fatalf("handoff missing %q:\n%s", want, handoff)
		}
	}

	closed := museStatusMessage(4, "closed", "ミス起票のため")
	for _, want := range []string{
		"Muse AIの判断を受け付けました。#4 をclosedにいたします。",
		`"event": "issue.status.changed"`,
		`"judged_by": "Muse AI"`,
		`"reason": "ミス起票のため"`,
		`"reopen": "/open number:4"`,
	} {
		if !strings.Contains(closed, want) {
			t.Fatalf("closed missing %q:\n%s", want, closed)
		}
	}

	open := museStatusMessage(4, "open", "")
	if strings.Contains(open, "reopen") || strings.Contains(open, "reason") {
		t.Fatalf("open should not carry reopen/reason:\n%s", open)
	}

	manual := threadStatusMessage(7, "closed")
	if !strings.Contains(manual, `"changed_by": "manual command"`) ||
		!strings.Contains(manual, "#7 はclosedです") {
		t.Fatalf("manual status message:\n%s", manual)
	}

	// 理由に引用符が入ってもJSONとして壊れない
	quoted := museStatusMessage(1, "closed", `彼は"完了"と言った`)
	if !strings.Contains(quoted, `\"完了\"`) {
		t.Fatalf("reason should be JSON-escaped:\n%s", quoted)
	}
}

func TestMusePrivilegedCommands(t *testing.T) {
	for _, cmd := range []string{
		"!issueee tag バグ,Wi-Fi",
		"!issueee urgency 高",
		"!issueee score 7.5",
		"!issueee status",
		"!issueee duplicate #3",
	} {
		action, _, ok := parseMuseCommand(cmd)
		if !ok || action == "" {
			t.Fatalf("should parse: %q", cmd)
		}
	}
	if _, _, ok := parseMuseCommand("!issueee delete 1"); ok {
		t.Fatal("delete はMuse専用コマンドではない")
	}

	merged := mergeTags([]string{"バグ"}, []string{"Wi-Fi", "バグ"})
	if strings.Join(merged, ",") != "バグ,Wi-Fi" {
		t.Fatalf("mergeTags: %v", merged)
	}

	dir := t.TempDir()
	board := filepath.Join(dir, "issues.eee")
	num, _, err := addIssue(board, "Wi-Fiが繋がらない", "低", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := setTags(board, num, merged); !ok || err != nil {
		t.Fatalf("setTags: ok=%v err=%v", ok, err)
	}
	if ok, err := setUrgency(board, num, "高"); !ok || err != nil {
		t.Fatalf("setUrgency: ok=%v err=%v", ok, err)
	}
	entries, err := loadOrEmpty(board)
	if err != nil {
		t.Fatal(err)
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		t.Fatalf("issue #%d not found: %v", num, entries)
	}
	if entries[idx].urgency != "高" || strings.Join(entries[idx].tags, ",") != "バグ,Wi-Fi" {
		t.Fatalf("entry after update: %+v", entries[idx])
	}

	report := museStatusQueryMessage(entries[idx])
	for _, want := range []string{
		`"event": "issue.status.report"`,
		`"urgency": "高"`,
		`"tags": "バグ,Wi-Fi"`,
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("status report missing %q:\n%s", want, report)
		}
	}

	rejected := museRejectedMessage(num, "urgency", "緊急性は 無 / 低 / 高 のいずれかで指定してください")
	if !strings.Contains(rejected, "受け付けられませんでした") ||
		!strings.Contains(rejected, `"event": "issue.command.rejected"`) {
		t.Fatalf("rejected message:\n%s", rejected)
	}
}
