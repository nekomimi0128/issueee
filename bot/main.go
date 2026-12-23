// issueee-bot - Discord bot for .eee files.
// In each guild's watched channel, plain messages become issues.
// Management is done with slash commands (/setup /unwatch /add /list
// /close /open /score /help). A guild admin runs /setup in the
// channel to watch; from then on that guild files into its own
// board.
//
// Per-guild settings (watched channel + board file) live in a JSON
// config file (ISSUEEE_CONFIG, default ./guilds.json). Guilds
// without their own board path get <ISSUEEE_BOARDS_DIR>/<guild>.eee
// (default ./boards).
//
// Legacy single-guild setup: if ISSUEEE_GUILD_ID is set and that
// guild has no config entry yet, it is seeded on startup with
// ISSUEEE_CHANNEL_ID as its channel and ISSUEEE_FILE as its board,
// so an existing deployment keeps working untouched.
//
// Config (environment variables only):
//
//	DISCORD_TOKEN      bot token (required)
//	ISSUEEE_CONFIG     per-guild config JSON (default ./guilds.json)
//	ISSUEEE_BOARDS_DIR dir for per-guild boards (default ./boards)
//	ISSUEEE_GUILD_ID   home guild for the legacy migration seed,
//	                   startup command registration and the
//	                   presence open count (optional)
//	ISSUEEE_CHANNEL_ID home guild's watched channel (migration seed)
//	ISSUEEE_FILE       home guild's board file (migration seed,
//	                   default ./issues.eee)
//	ISSUEEE_FORUM_CHANNEL_IDS
//	                   forum channels whose new posts are auto-filed
//	                   into IssuEEE (comma separated; default: 34OS
//	                   公式「質問・サポート」; "none" disables)
//	ISSUEEE_MUSE_BOT_ID
//	                   bot allowed to auto-close/open from inside an
//	                   issue thread with "!issueee close [理由]"
//	                   (default: Discord Bot「Muse AI」; "none" disables)
//	ISSUEEE_API_KEYS   Bot連携HTTP APIのキー(eee_live_+43文字。
//	                   "名前:キー[:read|:write],..."。未設定ならAPI無効。
//	                   生成は issueee-bot genkey)
//	ISSUEEE_API_KEYS_JSON
//	                   同上、JSON形式(ギルド制限も書ける。api.go参照)
//	ISSUEEE_API_ADDR   APIの待受アドレス(既定 :$PORT、無ければ :8383)
//
// Issues filed from a channel message are remembered in a sidecar
// file next to their board, <board>.msgmap.json, so closing such an
// issue can mark the original message with a ✅ reaction (removed
// again on reopen).
//
// The bot's activity (presence) shows the open-issue count as
// "open N件": the count of the home guild's board (the config entry
// for ISSUEEE_GUILD_ID), or, when that guild has no config entry,
// the total across all configured guilds' boards. It is set on
// startup and refreshed whenever an issue is filed, closed or
// reopened.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

var lineRe = regexp.MustCompile(`^#(\d+)\s+\[(open|closed)\]\s+緊急性[:：]\s*(\S+)(?:\s+S[:：]\s*(\d+(?:\.\d+)?))?(?:\s+GH[:：]\s*(\d+))?(?:\s+タグ[:：]\s*([^\s|]+))?\s*\|\s?(.*)$`)

type entry struct {
	isIssue bool
	num     int
	status  string
	urgency string
	score   *float64
	gh      int      // GitHub issue number this issue is forwarded to (0 = none)
	tags    []string // optional tags (タグ:a,b)
	text    string   // issue text, or the raw memo line
}

func parse(text string) []entry {
	var out []entry
	for _, line := range strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if m := lineRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			e := entry{isIssue: true, num: n, status: m[2], urgency: m[3], tags: parseTags(m[6]), text: m[7]}
			if m[4] != "" {
				if f, err := strconv.ParseFloat(m[4], 64); err == nil {
					e.score = &f
				}
			}
			if m[5] != "" {
				if g, err := strconv.Atoi(m[5]); err == nil {
					e.gh = g
				}
			}
			out = append(out, e)
		} else {
			out = append(out, entry{text: line})
		}
	}
	return out
}

// parseTags splits a タグ: value (comma separated) into clean tags:
// trimmed, spaces turned into "-", "|" dropped, duplicates removed.
func parseTags(s string) []string {
	if s == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '、' }) {
		t = strings.ReplaceAll(strings.TrimSpace(t), " ", "-")
		t = strings.ReplaceAll(t, "|", "")
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func serialize(entries []entry) string {
	var lines []string
	for _, e := range entries {
		if e.isIssue {
			s := fmt.Sprintf("#%d [%s] 緊急性:%s", e.num, e.status, e.urgency)
			if e.score != nil {
				s += fmt.Sprintf(" S:%.1f", *e.score)
			}
			if e.gh > 0 {
				s += fmt.Sprintf(" GH:%d", e.gh)
			}
			if len(e.tags) > 0 {
				s += " タグ:" + strings.Join(e.tags, ",")
			}
			s += " | " + e.text
			lines = append(lines, s)
		} else {
			lines = append(lines, e.text)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func band(s float64) string {
	switch {
	case s <= 0:
		return "なし"
	case s < 4:
		return "低"
	case s < 7:
		return "中"
	case s < 9:
		return "高"
	default:
		return "致命的"
	}
}

func load(path string) ([]entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(string(b)), nil
}

// seedEntries is the standard empty board (title line + closing
// memo) a fresh board file starts with, like the CLI.
func seedEntries() []entry {
	return []entry{{text: "Issues"}, {text: "以上"}}
}

// loadOrSeed is load for the add path: a missing file starts as the
// standard empty board.
func loadOrSeed(path string) ([]entry, error) {
	entries, err := load(path)
	if err != nil {
		if os.IsNotExist(err) {
			return seedEntries(), nil
		}
		return nil, err
	}
	return entries, nil
}

// loadOrEmpty is load for read paths: a missing file means no issues yet.
func loadOrEmpty(path string) ([]entry, error) {
	entries, err := load(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

func save(path string, entries []entry) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(serialize(entries)), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ensureBoardFile creates the board file (with the standard seed
// content) if it does not exist yet, making parent dirs as needed.
func ensureBoardFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return save(path, seedEntries())
}

func findIssue(entries []entry, num int) int {
	for i, e := range entries {
		if e.isIssue && e.num == num {
			return i
		}
	}
	return -1
}

// similarIssue is one duplicate-detection hit.
type similarIssue struct {
	entry entry
	score float64 // 0..1
}

// normalizeForCompare lowercases and strips spaces/punctuation so
// near-identical texts compare equal-ish.
func normalizeForCompare(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch r {
		case ' ', '\t', '　', '、', '。', '・', ',', '.', '!', '?', '！', '？',
			'「', '」', '『', '』', '(', ')', '（', '）', '[', ']', '{', '}',
			':', '：', ';', '；', '-', '_', '=', '+', '/', '\\', '|', '~', '〜', '…':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// similarity is the character-bigram Dice coefficient of two
// texts, boosted when one contains the other. 0..1.
func similarity(a, b string) float64 {
	na, nb := normalizeForCompare(a), normalizeForCompare(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	bigrams := func(s string) map[string]bool {
		r := []rune(s)
		set := make(map[string]bool, len(r))
		for i := 0; i+1 < len(r); i++ {
			set[string(r[i:i+2])] = true
		}
		return set
	}
	ba, bb := bigrams(na), bigrams(nb)
	if len(ba) == 0 || len(bb) == 0 {
		return 0
	}
	hit := 0
	for g := range ba {
		if bb[g] {
			hit++
		}
	}
	dice := 2 * float64(hit) / float64(len(ba)+len(bb))
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		la, lb := len([]rune(na)), len([]rune(nb))
		short, long := la, lb
		if lb < la {
			short, long = lb, la
		}
		if ratio := float64(short) / float64(long); ratio > dice {
			dice = ratio
		}
	}
	return dice
}

// findSimilar returns up to 3 existing issues whose text is similar
// to the given one (duplicate detection), best first.
func findSimilar(entries []entry, text string) []similarIssue {
	var out []similarIssue
	for _, e := range entries {
		if !e.isIssue {
			continue
		}
		if sc := similarity(text, e.text); sc >= 0.45 {
			out = append(out, similarIssue{entry: e, score: sc})
		}
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].score > out[i].score {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// formatDupWarning renders the duplicate warning appended to a
// filing confirmation ("" when there is nothing similar). The issue
// is still filed; this only warns.
func formatDupWarning(dups []similarIssue) string {
	if len(dups) == 0 {
		return ""
	}
	var lines []string
	for _, d := range dups {
		lines = append(lines, fmt.Sprintf("・#%d [%s] %s（類似度%d%%）",
			d.entry.num, d.entry.status, d.entry.text, int(d.score*100+0.5)))
	}
	return "\n⚠ 似た課題がすでにあるかもしれません（重複検知）:\n" + strings.Join(lines, "\n")
}

// addIssue appends a new open issue with the given urgency, optional
// score and tags, and returns its number plus any similar existing
// issues (duplicate detection; the issue is filed regardless). The
// new line goes right after the last existing issue so trailing
// memo lines (e.g. 以上) stay at the end, matching the CLI.
func addIssue(path, text, urgency string, score *float64, tags []string) (int, []similarIssue, error) {
	entries, err := loadOrSeed(path)
	if err != nil {
		return 0, nil, err
	}
	dups := findSimilar(entries, text)
	max := 0
	lastIssue := -1
	for i, e := range entries {
		if e.isIssue {
			if e.num > max {
				max = e.num
			}
			lastIssue = i
		}
	}
	ne := entry{isIssue: true, num: max + 1, status: "open", urgency: urgency, score: score, tags: tags, text: text}
	at := len(entries)
	if lastIssue >= 0 {
		at = lastIssue + 1
	} else if len(entries) > 0 {
		at = 1 // right after the title line
	}
	entries = append(entries, entry{})
	copy(entries[at+1:], entries[at:])
	entries[at] = ne
	if err := save(path, entries); err != nil {
		return 0, nil, err
	}
	return ne.num, dups, nil
}

// setStatus flips one issue's status. found=false means no such number.
func setStatus(path string, num int, status string) (bool, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return false, nil
	}
	entries[idx].status = status
	if err := save(path, entries); err != nil {
		return false, err
	}
	return true, nil
}

// setScore sets or replaces one issue's S-Score. A nil score clears
// it. found=false means no such number.
func setScore(path string, num int, score *float64) (bool, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return false, nil
	}
	entries[idx].score = score
	if err := save(path, entries); err != nil {
		return false, err
	}
	return true, nil
}

// setTags replaces one issue's tags. found=false means no such number.
func setTags(path string, num int, tags []string) (bool, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return false, nil
	}
	entries[idx].tags = tags
	if err := save(path, entries); err != nil {
		return false, err
	}
	return true, nil
}

// setUrgency replaces one issue's urgency (無/低/高).
func setUrgency(path string, num int, urgency string) (bool, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return false, nil
	}
	entries[idx].urgency = urgency
	if err := save(path, entries); err != nil {
		return false, err
	}
	return true, nil
}

// mergeTags returns current plus adds, duplicates removed, order kept.
func mergeTags(current, adds []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range append(append([]string{}, current...), adds...) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func openIssues(path string) ([]entry, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, e := range entries {
		if e.isIssue && e.status == "open" {
			out = append(out, e)
		}
	}
	return out, nil
}

// matchQuery reports whether an issue matches every whitespace-
// separated term of query, searching title/body text, tags and the
// issue number. An empty query matches everything.
func matchQuery(e entry, query string) bool {
	hay := strings.ToLower(e.text + " " + strings.Join(e.tags, " ") + " #" + strconv.Itoa(e.num))
	for _, term := range strings.Fields(strings.ToLower(query)) {
		if !strings.Contains(hay, term) {
			return false
		}
	}
	return true
}

func hasTag(e entry, tag string) bool {
	for _, t := range e.tags {
		if t == tag {
			return true
		}
	}
	return false
}

// searchIssues returns issues of any status matching query (text,
// tags, number; AND terms) and, when given, the tag.
func searchIssues(path, query, tag string) ([]entry, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, e := range entries {
		if !e.isIssue {
			continue
		}
		if tag != "" && !hasTag(e, tag) {
			continue
		}
		if matchQuery(e, query) {
			out = append(out, e)
		}
	}
	return out, nil
}

// countOpen counts the open issues among parsed entries.
func countOpen(entries []entry) int {
	n := 0
	for _, e := range entries {
		if e.isIssue && e.status == "open" {
			n++
		}
	}
	return n
}

// presenceBoardPaths picks the board files whose open issues the
// bot's presence counts: just the home guild's board when the home
// guild (ISSUEEE_GUILD_ID) has a config entry, otherwise every
// configured guild's board. Paths are resolved like boardPathFor
// and deduplicated, so two guilds sharing one board file are not
// counted twice. Callers hold mu.
func presenceBoardPaths(c *configStore, boardsDir, homeGuildID string) []string {
	if homeGuildID != "" {
		if _, ok := c.get(homeGuildID); ok {
			return []string{boardPathFor(c, boardsDir, homeGuildID)}
		}
	}
	seen := map[string]bool{}
	var paths []string
	for guildID := range c.guilds {
		p := boardPathFor(c, boardsDir, guildID)
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths
}

// presenceOpenCount totals the open issues across the boards the
// presence counts (see presenceBoardPaths). Missing board files
// count as 0, and an unreadable board is skipped. Callers hold mu.
func presenceOpenCount(c *configStore, boardsDir, homeGuildID string) int {
	total := 0
	for _, path := range presenceBoardPaths(c, boardsDir, homeGuildID) {
		entries, err := loadOrEmpty(path)
		if err != nil {
			continue
		}
		total += countOpen(entries)
	}
	return total
}

// formatPresence renders the bot's activity text: the open count.
func formatPresence(n int) string {
	return fmt.Sprintf("open %d件", n)
}

// botStarted is when this process started; the Rich Presence
// shows it as the elapsed-time timer.
var botStarted = time.Now()

// presenceActivity renders the bot's Rich Presence activity:
// the IssuEEE name and logo (the "logo" artwork asset uploaded in
// the Developer Portal) with the open count as its state.
func presenceActivity(n int, appID string, since time.Time) *discordgo.Activity {
	return &discordgo.Activity{
		Name:          "IssuEEE",
		Type:          discordgo.ActivityTypeGame,
		ApplicationID: appID,
		Details:       "課題ボードを監視中",
		State:         formatPresence(n),
		Timestamps: discordgo.TimeStamps{
			StartTimestamp: since.UnixMilli(),
		},
		Assets: discordgo.Assets{
			LargeImageID: "logo",
			LargeText:    "IssuEEE",
		},
	}
}

// refreshPresence updates the bot's Rich Presence to the current
// open count ("open N件"), recomputed from the board files.
// Failures are logged and swallowed — presence must never fail a
// command.
func refreshPresence(s *discordgo.Session) {
	mu.Lock()
	n := presenceOpenCount(cfg, boardsDir, envGuildID)
	mu.Unlock()
	appID := ""
	if s.State != nil && s.State.User != nil {
		appID = s.State.User.ID
	}
	err := s.UpdateStatusComplex(discordgo.UpdateStatusData{
		Status:     "online",
		Activities: []*discordgo.Activity{presenceActivity(n, appID, botStarted)},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ステータスの更新に失敗: %v\n", err)
	}
}

// messageRef points at the channel message that filed an issue.
type messageRef struct {
	ChannelID string `json:"channel_id"`
	MessageID string `json:"message_id"`
	ThreadID  string `json:"thread_id,omitempty"` // discussion thread started on the message
	Forum     bool   `json:"forum,omitempty"`     // filed from a forum post (thread is the post itself)
	ParentID  string `json:"parent_id,omitempty"` // forum channel ID when Forum is set
}

// msgMap is the persistent sidecar that maps issue numbers to the
// message that filed them. It lives next to its board file as
// <board>.msgmap.json and is saved atomically (tmp+rename) whenever
// it changes. Callers hold mu, like for the board file itself.
type msgMap struct {
	path string
	refs map[int]messageRef
}

func msgMapPath(boardPath string) string {
	return boardPath + ".msgmap.json"
}

// loadMsgMap reads the sidecar for the given board file. A missing
// file just means nothing was filed from a message yet; a corrupt
// file logs a warning and starts empty — neither must stop the bot.
func loadMsgMap(boardPath string) *msgMap {
	m := &msgMap{path: msgMapPath(boardPath), refs: make(map[int]messageRef)}
	b, err := os.ReadFile(m.path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "警告: メッセージマップ %s を読めませんでした（空で開始します）: %v\n", m.path, err)
		}
		return m
	}
	var raw map[string]messageRef
	if err := json.Unmarshal(b, &raw); err != nil {
		fmt.Fprintf(os.Stderr, "警告: メッセージマップ %s が壊れています（空で開始します）: %v\n", m.path, err)
		return m
	}
	for k, v := range raw {
		if n, err := strconv.Atoi(k); err == nil {
			m.refs[n] = v
		}
	}
	return m
}

func (m *msgMap) save() error {
	raw := make(map[string]messageRef, len(m.refs))
	for n, ref := range m.refs {
		raw[strconv.Itoa(n)] = ref
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// set records (or overwrites) the filing message of an issue and
// persists the map. The latest filing wins.
func (m *msgMap) set(num int, ref messageRef) error {
	m.refs[num] = ref
	return m.save()
}

// setThread records the discussion thread of an issue, keeping
// the message reference it was started from.
func (m *msgMap) setThread(num int, threadID string) error {
	ref := m.refs[num]
	ref.ThreadID = threadID
	m.refs[num] = ref
	return m.save()
}

func (m *msgMap) get(num int) (messageRef, bool) {
	ref, ok := m.refs[num]
	return ref, ok
}

// findByThread returns the issue number whose discussion thread is
// threadID. Used by the Muse auto-close command, which arrives
// inside the thread and knows only the thread.
func (m *msgMap) findByThread(threadID string) (int, bool) {
	for num, ref := range m.refs {
		if ref.ThreadID != "" && ref.ThreadID == threadID {
			return num, true
		}
	}
	return 0, false
}

// guildSettings is one guild's setup: the channel whose plain
// messages are filed, and the board file they are filed into. An
// empty ChannelID means no channel is being watched (e.g. after
// /unwatch); the board path and its data are kept.
type guildSettings struct {
	ChannelID  string `json:"channel_id"`
	BoardPath  string `json:"board_path"`
	GitHubRepo string `json:"github_repo,omitempty"` // "owner/repo" issues are forwarded to

	// GitHubBaseline is the highest issue/PR number that existed
	// when the repository was linked. The sync poller only imports
	// GitHub-side issues above it, so a repository's old history is
	// never flooded into the board.
	GitHubBaseline int `json:"github_baseline,omitempty"`

	// VerifyRoleID is the role granted by web verification
	// (CAPTCHA認証) when an admin has set one with /verify.
	VerifyRoleID string `json:"verify_role_id,omitempty"`
}

// configStore persists per-guild settings as one JSON file. Saves
// are atomic (tmp+rename). Callers hold mu, like for board files; a
// missing file means no guild is set up yet, and a corrupt file
// logs a warning and starts empty — neither must stop the bot.
type configStore struct {
	path   string
	guilds map[string]guildSettings
}

func loadConfig(path string) *configStore {
	c := &configStore{path: path, guilds: make(map[string]guildSettings)}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "警告: 設定ファイル %s を読めませんでした（空で開始します）: %v\n", path, err)
		}
		return c
	}
	var raw map[string]guildSettings
	if err := json.Unmarshal(b, &raw); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 設定ファイル %s が壊れています（空で開始します）: %v\n", path, err)
		return c
	}
	for id, s := range raw {
		c.guilds[id] = s
	}
	return c
}

func (c *configStore) save() error {
	b, err := json.MarshalIndent(c.guilds, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(c.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *configStore) get(guildID string) (guildSettings, bool) {
	s, ok := c.guilds[guildID]
	return s, ok
}

// put records a guild's settings and persists the store.
func (c *configStore) put(guildID string, s guildSettings) error {
	c.guilds[guildID] = s
	return c.save()
}

// seedHomeGuild migrates the legacy env-based single-guild setup
// (ISSUEEE_GUILD_ID + ISSUEEE_CHANNEL_ID + ISSUEEE_FILE) into the
// store. An existing entry for the guild is never overwritten, so a
// /setup done later always wins over the env values. Returns true
// when it seeded an entry (the caller then saves the store).
func seedHomeGuild(c *configStore, guildID, channelID, boardPath string) bool {
	if guildID == "" {
		return false
	}
	if _, ok := c.guilds[guildID]; ok {
		return false
	}
	c.guilds[guildID] = guildSettings{ChannelID: channelID, BoardPath: boardPath}
	return true
}

// defaultBoardPath is where a guild's board lives when it has no
// configured path: <boardsDir>/<guild_id>.eee.
func defaultBoardPath(boardsDir, guildID string) string {
	return filepath.Join(boardsDir, guildID+".eee")
}

// boardPathFor resolves a guild's board file: its configured path
// if it has one, otherwise the default under the boards dir.
func boardPathFor(c *configStore, boardsDir, guildID string) string {
	if s, ok := c.get(guildID); ok && s.BoardPath != "" {
		return s.BoardPath
	}
	return defaultBoardPath(boardsDir, guildID)
}

// hasAdministrator reports whether a member permission bitfield
// grants Administrator. /setup and /unwatch are admin-only so the
// bot cannot be re-pointed or silenced by non-admin members.
func hasAdministrator(perms int64) bool {
	return perms&int64(discordgo.PermissionAdministrator) != 0
}

// formatSetup renders the /setup confirmation. prevChannel is the
// watched channel before this setup ("" if none was set).
func formatSetup(channelID, prevChannel, board string) string {
	switch {
	case prevChannel == "":
		return fmt.Sprintf("このチャンネルを監視チャンネルに設定しました。ここに書かれたメッセージは課題として起票されます（ボード: %s）", board)
	case prevChannel == channelID:
		return fmt.Sprintf("このチャンネルはすでに監視チャンネルです（ボード: %s）", board)
	default:
		return fmt.Sprintf("監視チャンネルを <#%s> からこのチャンネルに移しました（ボード: %s）", prevChannel, board)
	}
}

func formatListLine(e entry) string {
	s := fmt.Sprintf("#%d 緊急性:%s", e.num, e.urgency)
	if e.score != nil {
		s += fmt.Sprintf(" S:%.1f(%s)", *e.score, band(*e.score))
	}
	if e.gh > 0 {
		s += fmt.Sprintf(" GH:%d", e.gh)
	}
	if len(e.tags) > 0 {
		s += " タグ:" + strings.Join(e.tags, ",")
	}
	return s + " | " + e.text
}

// formatSearchLine is formatListLine with the status shown, for
// search results that mix open and closed.
func formatSearchLine(e entry) string {
	return fmt.Sprintf("#%d [%s] ", e.num, e.status) + strings.TrimPrefix(formatListLine(e), fmt.Sprintf("#%d ", e.num))
}

// flatten collapses multi-line text onto one line (1 line per issue).
func flatten(text string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(text))
}

var (
	scoreNotationRe   = regexp.MustCompile(`S[:：]\s*(\d+(?:\.\d+)?)`)
	urgencyNotationRe = regexp.MustCompile(`緊急性[:：]\s*(無|低|高)`)
	tagsNotationRe    = regexp.MustCompile(`タグ[:：]\s*([^\s]+)`)
)

// findScoreNotation returns the submatch indices of the first
// S-Score notation in s, or nil. A notation glued to an ASCII letter
// or digit (e.g. the "S:5" inside "PS:5") does not count.
func findScoreNotation(s string) []int {
	for _, loc := range scoreNotationRe.FindAllStringSubmatchIndex(s, -1) {
		if loc[0] > 0 {
			r, _ := utf8.DecodeLastRuneInString(s[:loc[0]])
			if ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
				continue
			}
		}
		return loc
	}
	return nil
}

func removeSpan(s string, start, end int) string {
	return strings.Join(strings.Fields(s[:start]+" "+s[end:]), " ")
}

// extractNotations pulls an S-Score notation (S:<0〜10>) and/or an
// urgency notation (緊急性:<無/低/高>) out of a plain message, for the
// message-filing path. Extracted notations are removed from the
// returned text. An out-of-range score leaves the text completely
// untouched and yields no score — a casual message never errors.
// urgencySet reports whether an urgency notation was present; the
// returned urgency defaults to 低. If removal would leave the text
// empty, the original text is returned with nothing extracted.
func extractNotations(text string) (clean string, urgency string, urgencySet bool, score *float64, tags []string) {
	urgency = "低"
	out := text
	if loc := findScoreNotation(out); loc != nil {
		if v, err := strconv.ParseFloat(out[loc[2]:loc[3]], 64); err == nil && 0 <= v && v <= 10 {
			f := v
			score = &f
			out = removeSpan(out, loc[0], loc[1])
		}
	}
	if loc := urgencyNotationRe.FindStringSubmatchIndex(out); loc != nil {
		urgency = out[loc[2]:loc[3]]
		urgencySet = true
		out = removeSpan(out, loc[0], loc[1])
	}
	if loc := tagsNotationRe.FindStringSubmatchIndex(out); loc != nil {
		tags = parseTags(strings.TrimRight(out[loc[2]:loc[3]], "。、"))
		out = removeSpan(out, loc[0], loc[1])
	}
	if strings.TrimSpace(out) == "" {
		return text, "低", false, nil, nil
	}
	return out, urgency, urgencySet, score, tags
}

// formatAdded renders the filing confirmation. The parenthetical
// lists what was set: the urgency only when it was explicitly
// specified (option or notation), and S whenever a score was set.
func formatAdded(num int, urgency string, urgencySet bool, score *float64, tags []string) string {
	s := fmt.Sprintf("#%d として起票しました", num)
	var parts []string
	if urgencySet {
		parts = append(parts, "緊急性:"+urgency)
	}
	if score != nil {
		parts = append(parts, fmt.Sprintf("S:%.1f", *score))
	}
	if len(tags) > 0 {
		parts = append(parts, "タグ:"+strings.Join(tags, ","))
	}
	if len(parts) > 0 {
		s += "（" + strings.Join(parts, " ") + "）"
	}
	return s
}

// formatScoreChanged renders the /score result. A nil score means
// the score was cleared.
func formatScoreChanged(num int, score *float64, found bool) string {
	if !found {
		return fmt.Sprintf("#%d は見つかりませんでした", num)
	}
	if score == nil {
		return fmt.Sprintf("#%d のS-Scoreを外しました", num)
	}
	return fmt.Sprintf("#%d のS-Scoreを%.1fにしました", num, *score)
}

func formatStatusChanged(num int, status string, found bool) string {
	if !found {
		return fmt.Sprintf("#%d は見つかりませんでした", num)
	}
	return fmt.Sprintf("#%d を%sにしました", num, status)
}

// formatList renders open issues as message chunks, each under
// Discord's 2000-char limit. No issues -> a single "none" message.
func formatList(issues []entry) []string {
	if len(issues) == 0 {
		return []string{"openな課題はありません"}
	}
	lines := make([]string, 0, len(issues))
	for _, e := range issues {
		lines = append(lines, formatListLine(e))
	}
	return chunkLines(lines)
}

// formatSearch renders search results (status shown), chunked.
func formatSearch(issues []entry) []string {
	if len(issues) == 0 {
		return []string{"条件に合う課題はありません"}
	}
	lines := make([]string, 0, len(issues))
	for _, e := range issues {
		lines = append(lines, formatSearchLine(e))
	}
	return chunkLines(lines)
}

// chunkLines joins lines with \n, splitting into chunks of at most
// 1900 runes so each fits in one Discord message.
func chunkLines(lines []string) []string {
	var chunks []string
	cur := ""
	for _, ln := range lines {
		if cur != "" && len([]rune(cur))+1+len([]rune(ln)) > 1900 {
			chunks = append(chunks, cur)
			cur = ""
		}
		if cur == "" {
			cur = ln
		} else {
			cur += "\n" + ln
		}
	}
	if cur != "" {
		chunks = append(chunks, cur)
	}
	return chunks
}

const helpText = "**IssuEEE**（イシュースリーイー）— 問題を共有するための、最小の仕組み。\n" +
	"本体はプレーンテキストの .eee ファイル1つ。1行1件で残ります。\n" +
	"\n" +
	"**起票する**\n" +
	"・監視チャンネルに普通にメッセージを書く → そのまま起票。本文に「S:7.5」「緊急性:高」「タグ:バグ,Wi-Fi」と書くと、その指定で起票されます\n" +
	"・`/add content:<テキスト> [score:<0.0〜10.0>] [urgency:<無/低/高>] [tags:<タグ1,タグ2>]` → 課題として起票（省略時は緊急性:低・スコアなし）。似た課題があると警告が出ます\n" +
	"・どのチャンネルのメッセージでも、右クリック → アプリ →「IssuEEEで起票」で起票できます\n" +
	"・起票すると、そのメッセージに議論用スレッドが自動で開きます（closeでアーカイブ）。スレッドではMuseがメンションなしで会話し、終わったと判断したら自動でclosedにすることもあります。Muse専用の連携コマンド（!issueee tag / urgency / score / status / duplicate）で分類や状態確認も行います\n" +
	"・質問・サポートフォーラムへの投稿はIssuEEEへ自動起票され、その投稿のまま管理されます。状態はフォーラムのタグ（解決済み等）へ反映されます。監視チャンネルは短い速報の起票口として残ります\n" +
	"\n" +
	"**見る・片付ける**\n" +
	"・`/list [tag:<タグ>] [query:<検索語>]` → openな課題の一覧（タグ・検索語で絞り込み可）\n" +
	"・`/search query:<検索語> [tag:<タグ>]` → タイトル・本文・タグ・番号を検索（open/closed両方、空白区切りでAND）\n" +
	"・`/close number:<番号>` → closedにする（元のメッセージに✅が付く）。番号は 1,2,3 のようにカンマ区切りで複数指定可\n" +
	"・`/open number:<番号>` → openに戻す（✅も外れる）。複数指定も可\n" +
	"・`/score number:<番号> score:<値>` → S-Scoreを設定（-1で外す）\n" +
	"・`/eee` → ボードの.eeeファイルをそのまま添付して出します\n" +
	"\n" +
	"**管理（管理者権限が必要）**\n" +
	"・`/setup` → このチャンネルを監視チャンネルに設定\n" +
	"・`/unwatch` → 監視チャンネルを解除（ボードのデータは残ります）\n" +
	"・`/nuke` → 監視チャンネルを削除して同名で作り直す（監視設定とボードは引き継がれ、元のメッセージとスレッドは消えます）\n" +
	"・`/ghlink repo:<owner/repo>` → 課題の転送先GitHubリポジトリを紐付け（起票がGitHub Issuesにも転送され、closeも同期）\n" +
	"・`/ghunlink` → GitHubリポジトリの紐付けを解除\n" +
	"・`/verify [role]` → Web認証（CAPTCHA）の設定と認証パネル設置\n" +
	"\n" +
	"・`/help` → この使い方\n" +
	"\n" +
	"制作:@34osdev_n3"

var commands = []*discordgo.ApplicationCommand{
	{
		Name:                     "setup",
		Description:              "このチャンネルを監視チャンネルに設定します",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
	},
	{
		Name:                     "unwatch",
		Description:              "監視チャンネルを解除します",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
	},
	{
		Name:                     "nuke",
		Description:              "監視チャンネルを削除して同名で作り直します（履歴は消えます）",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
	},
	{
		Name:        "eee",
		Description: "ボードの.eeeファイルをそのまま出します",
	},
	{
		Name:                     "ghlink",
		Description:              "このサーバーの課題を転送するGitHubリポジトリを紐付けます",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "repo",
				Description: "リポジトリ（owner/repo の形式）",
				Required:    true,
			},
		},
	},
	{
		Name:                     "ghunlink",
		Description:              "GitHubリポジトリの紐付けを解除します",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
	},
	{
		Name:        "add",
		Description: "課題を起票します",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "content",
				Description: "課題の内容",
				Required:    true,
			},
			{
				Type:        discordgo.ApplicationCommandOptionNumber,
				Name:        "score",
				Description: "S-Score（0.0〜10.0）",
				Required:    false,
				MinValue:    float64p(0),
				MaxValue:    10,
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "urgency",
				Description: "緊急性（省略時は低）",
				Required:    false,
				Choices: []*discordgo.ApplicationCommandOptionChoice{
					{Name: "無", Value: "無"},
					{Name: "低", Value: "低"},
					{Name: "高", Value: "高"},
				},
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "tags",
				Description: "タグ（カンマ区切りで複数可: バグ,Wi-Fi）",
				Required:    false,
			},
		},
	},
	{
		Name:        "list",
		Description: "openな課題の一覧を表示します",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "tag",
				Description: "このタグの課題だけ表示",
				Required:    false,
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "query",
				Description: "検索語（タイトル・本文・タグ・番号、空白区切りでAND）",
				Required:    false,
			},
		},
	},
	{
		Name:        "search",
		Description: "課題を検索します（open/closed両方）",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "query",
				Description: "検索語（タイトル・本文・タグ・番号、空白区切りでAND）",
				Required:    true,
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "tag",
				Description: "このタグの課題だけ表示",
				Required:    false,
			},
		},
	},
	{
		Name:        "close",
		Description: "課題をclosedにします",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "number",
				Description: "課題の番号（カンマ区切りで複数指定可: 1,2,3）",
				Required:    true,
			},
		},
	},
	{
		Name:        "open",
		Description: "課題をopenに戻します",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "number",
				Description: "課題の番号（カンマ区切りで複数指定可: 1,2,3）",
				Required:    true,
			},
		},
	},
	{
		Name:        "score",
		Description: "課題のS-Scoreを設定します",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionInteger,
				Name:        "number",
				Description: "課題の番号",
				Required:    true,
			},
			{
				Type:        discordgo.ApplicationCommandOptionNumber,
				Name:        "score",
				Description: "S-Score（0.0〜10.0、外す場合は -1）",
				Required:    true,
				MinValue:    float64p(-1),
				MaxValue:    10,
			},
		},
	},
	{
		Name:        "help",
		Description: "使い方を表示します",
	},
	{
		// Message context-menu command (right-click a message →
		// Apps → IssuEEEで起票). Context commands carry no
		// description.
		Name: "IssuEEEで起票",
		Type: discordgo.MessageApplicationCommand,
	},
	{
		Name:                     "verify",
		Description:              "Web認証（CAPTCHA）を設定し、認証パネルを置きます（管理者のみ）",
		DefaultMemberPermissions: int64p(int64(discordgo.PermissionAdministrator)),
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionRole,
				Name:        "role",
				Description: "認証で付与するロール",
				Required:    false,
			},
		},
	},
}

func float64p(f float64) *float64 { return &f }
func int64p(i int64) *int64       { return &i }

var (
	cfg        *configStore
	boardsDir  string
	envGuildID string
	msgmaps    = map[string]*msgMap{} // per-board ✅ sidecars, lazily loaded
	mu         sync.Mutex             // guards cfg, all board files and msgmaps
	ghApp      *ghClient              // GitHub App client (nil =連携無効)
)

// resolveGuild returns a guild's settings if the guild is set up —
// i.e. it has a watched channel. The board path is always filled
// in (configured path, else the default under the boards dir).
func resolveGuild(guildID string) (guildSettings, bool) {
	mu.Lock()
	defer mu.Unlock()
	st, ok := cfg.get(guildID)
	if !ok || st.ChannelID == "" {
		return guildSettings{}, false
	}
	st.BoardPath = boardPathFor(cfg, boardsDir, guildID)
	return st, true
}

// setupGuild points a guild's watched channel at channelID,
// ensuring its board file exists, and persists the config. It
// returns the board path in use and the previously watched channel
// ("" if none).
func setupGuild(guildID, channelID string) (board, prevChannel string, err error) {
	mu.Lock()
	defer mu.Unlock()
	st, existed := cfg.get(guildID)
	if existed {
		prevChannel = st.ChannelID
	}
	board = boardPathFor(cfg, boardsDir, guildID)
	if err := ensureBoardFile(board); err != nil {
		return "", "", err
	}
	// Start from the existing settings so unrelated fields (the
	// GitHub repository link) survive a re-setup.
	st.ChannelID = channelID
	st.BoardPath = board
	if err := cfg.put(guildID, st); err != nil {
		return "", "", err
	}
	return board, prevChannel, nil
}

// unwatchGuild clears a guild's watched channel, keeping its board
// path and data. It reports whether a channel had been set.
func unwatchGuild(guildID string) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	st, ok := cfg.get(guildID)
	if !ok || st.ChannelID == "" {
		return false, nil
	}
	st.ChannelID = ""
	if err := cfg.put(guildID, st); err != nil {
		return false, err
	}
	return true, nil
}

// fileIssue files a new issue into a board with the mutex held.
// Text is flattened to one line by the caller.
func fileIssue(board, text, urgency string, score *float64, tags []string) (int, []similarIssue, error) {
	mu.Lock()
	defer mu.Unlock()
	return addIssue(board, text, urgency, score, tags)
}

// searchBoard searches a board with the mutex held.
func searchBoard(board, query, tag string) ([]entry, error) {
	mu.Lock()
	defer mu.Unlock()
	return searchIssues(board, query, tag)
}

func changeStatus(board string, num int, status string) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	return setStatus(board, num, status)
}

func changeScore(board string, num int, score *float64) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	return setScore(board, num, score)
}

func changeTags(board string, num int, tags []string) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	return setTags(board, num, tags)
}

func changeUrgency(board string, num int, urgency string) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	return setUrgency(board, num, urgency)
}

// setGH records the GitHub issue number an issue was forwarded to.
// found=false means no such number.
func setGH(path string, num int, gh int) (bool, error) {
	entries, err := loadOrEmpty(path)
	if err != nil {
		return false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return false, nil
	}
	entries[idx].gh = gh
	if err := save(path, entries); err != nil {
		return false, err
	}
	return true, nil
}

func changeGH(board string, num int, gh int) (bool, error) {
	mu.Lock()
	defer mu.Unlock()
	return setGH(board, num, gh)
}

// getEntry returns one issue entry from a board.
func getEntry(board string, num int) (entry, bool, error) {
	mu.Lock()
	defer mu.Unlock()
	entries, err := loadOrEmpty(board)
	if err != nil {
		return entry{}, false, err
	}
	idx := findIssue(entries, num)
	if idx < 0 {
		return entry{}, false, nil
	}
	return entries[idx], true, nil
}

func listOpen(board string) ([]entry, error) {
	mu.Lock()
	defer mu.Unlock()
	return openIssues(board)
}

// msgMapFor returns the ✅ sidecar of a board, loading it on first
// use. Callers hold mu.
func msgMapFor(board string) *msgMap {
	if m, ok := msgmaps[board]; ok {
		return m
	}
	m := loadMsgMap(board)
	msgmaps[board] = m
	return m
}

// recordMessage remembers which channel message filed an issue in a
// board, so a later close/open can mark that message. Save failures
// are logged, never fatal — the issue itself is already filed.
func recordMessage(board string, num int, channelID, messageID string) {
	mu.Lock()
	defer mu.Unlock()
	if err := msgMapFor(board).set(num, messageRef{ChannelID: channelID, MessageID: messageID}); err != nil {
		fmt.Fprintf(os.Stderr, "メッセージマップの保存に失敗 (#%d): %v\n", num, err)
	}
}

func lookupMessage(board string, num int) (messageRef, bool) {
	mu.Lock()
	defer mu.Unlock()
	return msgMapFor(board).get(num)
}

func lookupByThread(board, threadID string) (int, bool) {
	mu.Lock()
	defer mu.Unlock()
	return msgMapFor(board).findByThread(threadID)
}

// doneEmoji marks a finished issue on its original message.
const doneEmoji = "✅"

// threadName renders a discussion thread's title (Discord caps
// thread names at 100 characters).
func threadName(num int, text string) string {
	name := fmt.Sprintf("#%d %s", num, text)
	if r := []rune(name); len(r) > 90 {
		name = string(r[:90])
	}
	return name
}

// startIssueThread opens a discussion thread on the message that
// filed an issue and records it in the board's msgmap. Failures
// (missing thread permission, etc.) are logged and swallowed —
// the issue itself is already filed.
func startIssueThread(s *discordgo.Session, board, channelID, messageID string, num int, text string) {
	ch, err := s.MessageThreadStartComplex(channelID, messageID, &discordgo.ThreadStart{
		Name:                threadName(num, text),
		AutoArchiveDuration: 10080, // 7 days of inactivity
		Type:                discordgo.ChannelTypeGuildPublicThread,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "スレッドの作成に失敗 (#%d): %v\n", num, err)
		return
	}
	mu.Lock()
	if err := msgMapFor(board).setThread(num, ch.ID); err != nil {
		fmt.Fprintf(os.Stderr, "スレッド情報の保存に失敗 (#%d): %v\n", num, err)
	}
	mu.Unlock()
	// 連携が見えるよう、IssuEEE側からも引き継ぎをスレッドへ出す。
	// Muse AI側の受付メッセージと対になる。
	if _, err := s.ChannelMessageSend(ch.ID, issueHandoffMessage(num)); err != nil {
		fmt.Fprintf(os.Stderr, "連携メッセージの送信に失敗 (#%d): %v\n", num, err)
	}
}

// updateThreadState mirrors an issue's status on its discussion
// thread: closed archives and locks it, reopened restores it.
// Locking needs a permission archiving does not; if the combined
// edit is refused, fall back to archiving alone so a close still
// puts the thread away.
func updateThreadState(s *discordgo.Session, board string, num int, status string) {
	ref, ok := lookupMessage(board, num)
	if !ok || ref.ThreadID == "" {
		return
	}
	archived := status == "closed"
	if _, err := s.ChannelEditComplex(ref.ThreadID, &discordgo.ChannelEdit{
		Archived: &archived,
		Locked:   &archived,
	}); err != nil {
		if _, err2 := s.ChannelEditComplex(ref.ThreadID, &discordgo.ChannelEdit{
			Archived: &archived,
		}); err2 != nil {
			fmt.Fprintf(os.Stderr, "スレッドの状態更新に失敗 (#%d): %v / %v\n", num, err, err2)
		} else {
			fmt.Fprintf(os.Stderr, "スレッドのロックに失敗（アーカイブのみ実施） (#%d): %v\n", num, err)
		}
	}
}

// updateReaction reflects an issue's status on the message that
// filed it: closed adds ✅, reopened removes the bot's own ✅.
// Issues filed via /add have no original message and are skipped.
// Reaction errors (message deleted, etc.) are logged and swallowed —
// they must never fail the command that changed the status.
func updateReaction(s *discordgo.Session, board string, num int, status string) {
	ref, ok := lookupMessage(board, num)
	if !ok {
		return
	}
	var err error
	if status == "closed" {
		err = s.MessageReactionAdd(ref.ChannelID, ref.MessageID, doneEmoji)
	} else {
		err = s.MessageReactionRemove(ref.ChannelID, ref.MessageID, doneEmoji, "@me")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "リアクションの更新に失敗 (#%d): %v\n", num, err)
	}
}

func reply(s *discordgo.Session, m *discordgo.MessageCreate, content string) {
	if _, err := s.ChannelMessageSendReply(m.ChannelID, content, m.Reference()); err != nil {
		fmt.Fprintf(os.Stderr, "返信に失敗: %v\n", err)
	}
}

// defaultMuseBotID is the Discord Bot「Muse AI」. Its worker talks
// in issue threads and, when it judges an issue done, closes it by
// posting "!issueee close [理由]" in the thread. Only that bot may
// use the command; ISSUEEE_MUSE_BOT_ID overrides the ID and "none"
// disables the command entirely.
const defaultMuseBotID = "1584418134109061142"

func museBotID() string {
	if v := os.Getenv("ISSUEEE_MUSE_BOT_ID"); v != "" {
		return v
	}
	return defaultMuseBotID
}

// dataBlock renders an event as a JSON code block, so the linkage
// between IssuEEE and Muse AI is visible in the chat as data-like
// traffic. Values are real state, never decoration. Keys keep the
// given order (encoding/json would sort map keys, so build manually
// with quoted values).
func dataBlock(pairs ...[2]string) string {
	var b strings.Builder
	b.WriteString("```json\n{\n")
	for i, p := range pairs {
		key, _ := json.Marshal(p[0])
		val, _ := json.Marshal(p[1])
		comma := ","
		if i == len(pairs)-1 {
			comma = ""
		}
		fmt.Fprintf(&b, "  %s: %s%s\n", key, val, comma)
	}
	b.WriteString("}\n```")
	return b.String()
}

// issueHandoffMessage is posted by IssuEEE into a fresh issue
// thread, announcing the handoff to Muse AI.
func issueHandoffMessage(num int) string {
	return "起票を受け付けました。Muse AIへ連携いたします。\n" + dataBlock(
		[2]string{"event", "issue.filed"},
		[2]string{"from", "IssuEEE"},
		[2]string{"to", "Muse AI"},
		[2]string{"issue", fmt.Sprintf("#%d", num)},
		[2]string{"status", "open"},
		[2]string{"thread", "メンションなしで会話できます"},
	)
}

// museStatusMessage confirms a Muse auto-close/open in the thread.
func museStatusMessage(num int, status, reason string) string {
	pairs := [][2]string{
		{"event", "issue.status.changed"},
		{"from", "Muse AI"},
		{"to", "IssuEEE"},
		{"issue", fmt.Sprintf("#%d", num)},
		{"status", status},
		{"judged_by", "Muse AI"},
	}
	if reason != "" {
		pairs = append(pairs, [2]string{"reason", reason})
	}
	if status == "closed" {
		pairs = append(pairs,
			[2]string{"reaction", doneEmoji},
			[2]string{"thread", "アーカイブしてロックいたします"},
			[2]string{"reopen", fmt.Sprintf("/open number:%d", num)},
		)
	}
	return fmt.Sprintf("Muse AIの判断を受け付けました。#%d を%sにいたします。\n", num, status) +
		dataBlock(pairs...)
}

// threadStatusMessage announces a manual /close or /open in the
// issue's discussion thread, so state changes are visible there too.
// museFieldMessage confirms a Muse-only field change (tag /
// urgency / score) in the thread, before and after as data.
func museFieldMessage(num int, field, before, after string) string {
	return fmt.Sprintf("Muse AIの指示を受け付けました。#%d の%sを更新いたしました。\n", num, field) + dataBlock(
		[2]string{"event", "issue." + field + ".updated"},
		[2]string{"from", "Muse AI"},
		[2]string{"to", "IssuEEE"},
		[2]string{"issue", fmt.Sprintf("#%d", num)},
		[2]string{"before", before},
		[2]string{"after", after},
	)
}

// museStatusQueryMessage answers "!issueee status" with the issue's
// current recorded state.
func museStatusQueryMessage(e entry) string {
	score := "なし"
	if e.score != nil {
		score = fmt.Sprintf("%.1f", *e.score)
	}
	gh := "なし"
	if e.gh > 0 {
		gh = fmt.Sprintf("#%d", e.gh)
	}
	text := e.text
	if r := []rune(text); len(r) > 120 {
		text = string(r[:120]) + "…"
	}
	return fmt.Sprintf("#%d の現在の状態です。\n", e.num) + dataBlock(
		[2]string{"event", "issue.status.report"},
		[2]string{"from", "IssuEEE"},
		[2]string{"to", "Muse AI"},
		[2]string{"issue", fmt.Sprintf("#%d", e.num)},
		[2]string{"status", e.status},
		[2]string{"urgency", e.urgency},
		[2]string{"tags", strings.Join(e.tags, ",")},
		[2]string{"score", score},
		[2]string{"github", gh},
		[2]string{"text", text},
	)
}

// museRejectedMessage tells Muse AI why a privileged command was
// refused (bad argument), in the thread.
func museRejectedMessage(num int, action, why string) string {
	return "指示を受け付けられませんでした。引数をご確認ください。\n" + dataBlock(
		[2]string{"event", "issue.command.rejected"},
		[2]string{"from", "IssuEEE"},
		[2]string{"to", "Muse AI"},
		[2]string{"issue", fmt.Sprintf("#%d", num)},
		[2]string{"command", "!issueee " + action},
		[2]string{"reason", why},
	)
}

func threadStatusMessage(num int, status string) string {
	return fmt.Sprintf("状態を更新いたしました。#%d は%sです。\n", num, status) + dataBlock(
		[2]string{"event", "issue.status.changed"},
		[2]string{"from", "IssuEEE"},
		[2]string{"issue", fmt.Sprintf("#%d", num)},
		[2]string{"status", status},
		[2]string{"changed_by", "manual command"},
	)
}

// announceThreadStatus posts threadStatusMessage into the issue's
// discussion thread when one is recorded. Failures are logged and
// swallowed; the status change itself already happened.
func announceThreadStatus(s *discordgo.Session, board string, num int, status string) {
	ref, ok := lookupMessage(board, num)
	if !ok || ref.ThreadID == "" {
		return
	}
	if _, err := s.ChannelMessageSend(ref.ThreadID, threadStatusMessage(num, status)); err != nil {
		fmt.Fprintf(os.Stderr, "スレッドへの状態通知に失敗 (#%d): %v\n", num, err)
	}
}

// museActions are the privileged linkage commands only the Muse AI
// bot may run inside an issue thread:
//
//	!issueee close [理由]      closedにする
//	!issueee open [理由]       openに戻す
//	!issueee tag <タグ,タグ>   タグを追加する(既存タグは残す)
//	!issueee urgency <無|低|高> 緊急性 を変更する
//	!issueee score <0.0-10.0|-> S-Scoreを設定/解除する
//	!issueee status            現在の状態をデータ形式で返す
//	!issueee duplicate #<番号> 重複としてタグ付けしてclosedにする
var museActions = map[string]bool{
	"close": true, "open": true, "tag": true, "urgency": true,
	"score": true, "status": true, "duplicate": true,
}

// parseMuseCommand parses a Muse-only "!issueee <action> [引数…]"
// command. Anything else is not a command. The argument tail is
// flattened to one line and capped, since it is quoted back.
func parseMuseCommand(content string) (action, reason string, ok bool) {
	fields := strings.Fields(strings.TrimSpace(content))
	if len(fields) < 2 || fields[0] != "!issueee" {
		return "", "", false
	}
	if !museActions[fields[1]] {
		return "", "", false
	}
	reason = flatten(strings.Join(fields[2:], " "))
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	return fields[1], reason, true
}

// handleMuseCommand applies a Muse auto-close/open command posted
// inside an issue's discussion thread. Guards, all required: the
// author is the Muse bot, the message is in a thread whose parent
// is this guild's watched channel, and the thread is recorded in
// the board's msgmap (so the issue number comes from our own
// records, never from the message text). Already in the target
// state is a no-op. On close the confirmation is posted before
// the thread is archived and locked, so it stays readable.
func handleMuseCommand(s *discordgo.Session, m *discordgo.MessageCreate) {
	action, reason, ok := parseMuseCommand(m.Content)
	if !ok {
		return
	}
	st, ok := resolveGuild(m.GuildID)
	if !ok {
		return
	}
	thread, err := s.Channel(m.ChannelID)
	if err != nil || (thread.ParentID != st.ChannelID && !isForumChannel(thread.ParentID)) {
		fmt.Fprintf(os.Stderr, "Museコマンドを無視（監視チャンネル/フォーラム配下のスレッドではない）: channel %s err %v\n", m.ChannelID, err)
		return
	}
	num, ok := lookupByThread(st.BoardPath, m.ChannelID)
	if !ok {
		fmt.Fprintf(os.Stderr, "Museコマンドを無視（スレッドに紐付く課題が無い）: thread %s\n", m.ChannelID)
		return
	}
	status := "closed"
	if action == "open" {
		status = "open"
	}
	entry, found, err := getEntry(st.BoardPath, num)
	if err != nil || !found {
		fmt.Fprintf(os.Stderr, "Museコマンドの対象取得に失敗 (#%d): found=%v err=%v\n", num, found, err)
		return
	}
	send := func(content string) {
		if _, err := s.ChannelMessageSend(m.ChannelID, content); err != nil {
			fmt.Fprintf(os.Stderr, "Museコマンド応答の送信に失敗 (#%d): %v\n", num, err)
		}
	}
	switch action {
	case "status":
		send(museStatusQueryMessage(entry))
		return
	case "tag":
		adds := parseTags(strings.ReplaceAll(reason, " ", ","))
		if len(adds) == 0 {
			send(museRejectedMessage(num, action, "タグが指定されていません"))
			return
		}
		merged := mergeTags(entry.tags, adds)
		if _, err := changeTags(st.BoardPath, num, merged); err != nil {
			fmt.Fprintf(os.Stderr, "Museコマンドのタグ変更に失敗 (#%d): %v\n", num, err)
			return
		}
		send(museFieldMessage(num, "tags", strings.Join(entry.tags, ","), strings.Join(merged, ",")))
		return
	case "urgency":
		if reason != "無" && reason != "低" && reason != "高" {
			send(museRejectedMessage(num, action, "緊急性は 無 / 低 / 高 のいずれかで指定してください"))
			return
		}
		if _, err := changeUrgency(st.BoardPath, num, reason); err != nil {
			fmt.Fprintf(os.Stderr, "Museコマンドの緊急性変更に失敗 (#%d): %v\n", num, err)
			return
		}
		send(museFieldMessage(num, "urgency", entry.urgency, reason))
		return
	case "score":
		var score *float64
		if reason != "-" && reason != "none" {
			f, err := strconv.ParseFloat(reason, 64)
			if err != nil || f < 0 || f > 10 {
				send(museRejectedMessage(num, action, "S-Scoreは0.0〜10.0、解除は - で指定してください"))
				return
			}
			score = &f
		}
		before := "なし"
		if entry.score != nil {
			before = fmt.Sprintf("%.1f", *entry.score)
		}
		after := "なし"
		if score != nil {
			after = fmt.Sprintf("%.1f", *score)
		}
		if _, err := changeScore(st.BoardPath, num, score); err != nil {
			fmt.Fprintf(os.Stderr, "Museコマンドのスコア変更に失敗 (#%d): %v\n", num, err)
			return
		}
		send(museFieldMessage(num, "score", before, after))
		return
	case "duplicate":
		target, err := strconv.Atoi(strings.TrimPrefix(strings.Fields(reason + " ")[0], "#"))
		if err != nil || target == num {
			send(museRejectedMessage(num, action, "重複先を #<番号> で指定してください"))
			return
		}
		if _, ok, err := getEntry(st.BoardPath, target); err != nil || !ok {
			send(museRejectedMessage(num, action, fmt.Sprintf("#%d は見つかりませんでした", target)))
			return
		}
		if _, err := changeTags(st.BoardPath, num, mergeTags(entry.tags, []string{"重複"})); err != nil {
			fmt.Fprintf(os.Stderr, "Museコマンドの重複タグ付けに失敗 (#%d): %v\n", num, err)
			return
		}
		if entry.status == "closed" {
			send(museFieldMessage(num, "tags", strings.Join(entry.tags, ","),
				strings.Join(mergeTags(entry.tags, []string{"重複"}), ",")))
			return
		}
		// 以降は通常のcloseとして処理する。
		action = "close"
		status = "closed"
		reason = fmt.Sprintf("#%d の重複のため", target)
	}
	if entry.status == status {
		fmt.Printf("Museコマンド: #%d は既に %s（何もしない）\n", num, status)
		return
	}
	changed, err := changeStatus(st.BoardPath, num, status)
	if err != nil || !changed {
		fmt.Fprintf(os.Stderr, "Museコマンドの状態変更に失敗 (#%d): changed=%v err=%v\n", num, changed, err)
		return
	}
	updateReaction(s, st.BoardPath, num, status)
	forwardState(m.GuildID, st.BoardPath, num, status)
	refreshPresence(s)
	note := museStatusMessage(num, status, reason)
	if status == "closed" {
		// フォーラム起票なら状態タグへも反映する(アーカイブ前に)。
		syncForumTags(s, st.BoardPath, num, status, reason)
		if _, err := s.ChannelMessageSend(m.ChannelID, note); err != nil {
			fmt.Fprintf(os.Stderr, "close確認メッセージの送信に失敗 (#%d): %v\n", num, err)
		}
		updateThreadState(s, st.BoardPath, num, status)
	} else {
		updateThreadState(s, st.BoardPath, num, status)
		syncForumTags(s, st.BoardPath, num, status, reason)
		if _, err := s.ChannelMessageSend(m.ChannelID, note); err != nil {
			fmt.Fprintf(os.Stderr, "open確認メッセージの送信に失敗 (#%d): %v\n", num, err)
		}
	}
	fmt.Printf("Museコマンド: #%d を %s にしました\n", num, status)
}

func onMessage(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.GuildID == "" {
		return // DMでは何もしない
	}
	if m.Author == nil {
		return
	}
	if s.State != nil && s.State.User != nil && m.Author.ID == s.State.User.ID {
		return
	}
	// Muse AI Bot の自動close/open指示だけはBot発言でも受ける。
	// それ以外のBot発言は従来どおり無視する。
	if m.Author.ID == museBotID() {
		handleMuseCommand(s, m)
		return
	}
	if m.Author.Bot {
		return
	}
	st, ok := resolveGuild(m.GuildID)
	if !ok || m.ChannelID != st.ChannelID {
		return
	}
	content := strings.TrimSpace(m.Content)
	if content == "" {
		return // 添付だけのメッセージなど、本文のないものは無視
	}

	// 通常メッセージ → 起票（改行は空白に潰して1行に収める）。
	// 本文中の S:<値> / 緊急性:<段階> の指定があれば拾って本文から除く。
	text, urgency, urgencySet, score, tags := extractNotations(flatten(content))
	num, dups, err := fileIssue(st.BoardPath, text, urgency, score, tags)
	if err != nil {
		fmt.Fprintf(os.Stderr, "起票に失敗: %v\n", err)
		reply(s, m, "起票に失敗しました")
		return
	}
	recordMessage(st.BoardPath, num, m.ChannelID, m.ID)
	startIssueThread(s, st.BoardPath, m.ChannelID, m.ID, num, text)
	msg := formatAdded(num, urgency, urgencySet, score, tags) + formatDupWarning(dups)
	if ghNum := forwardCreate(m.GuildID, st.BoardPath, entry{isIssue: true, num: num, urgency: urgency, score: score, tags: tags, text: text}); ghNum > 0 {
		if repoRef, ok := ghRepoFor(m.GuildID); ok {
			msg += fmt.Sprintf("（GitHub %s#%d にも転送しました）", repoRef, ghNum)
		}
	}
	reply(s, m, msg)
	refreshPresence(s)
}

func respond(s *discordgo.Session, i *discordgo.InteractionCreate, content string, ephemeral bool) {
	data := &discordgo.InteractionResponseData{Content: content}
	if ephemeral {
		data.Flags = discordgo.MessageFlagsEphemeral
	}
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: data,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "インタラクションへの応答に失敗: %v\n", err)
	}
}

func followup(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	if _, err := s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{Content: content}); err != nil {
		fmt.Fprintf(os.Stderr, "フォローアップの送信に失敗: %v\n", err)
	}
}

// respondFile replies with a file attachment.
func respondFile(s *discordgo.Session, i *discordgo.InteractionCreate, content, name string, data []byte) {
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Files: []*discordgo.File{
				{Name: name, Reader: bytes.NewReader(data)},
			},
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ファイル応答に失敗: %v\n", err)
	}
}

// handleEEE dumps the guild's board file as-is (ポン出し).
func handleEEE(s *discordgo.Session, i *discordgo.InteractionCreate, board string) {
	data, err := os.ReadFile(board)
	if err != nil {
		respond(s, i, "ボードファイルがまだありません", true)
		return
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		respond(s, i, "ボードは空です", true)
		return
	}
	name := filepath.Base(board)
	respondFile(s, i, fmt.Sprintf("ボードファイル %s（%dバイト）", name, len(data)), name, data)
}

// memberIsAdmin verifies the invoking member is an administrator
// in code (on top of the commands' DefaultMemberPermissions,
// which only controls visibility).
func memberIsAdmin(i *discordgo.InteractionCreate) bool {
	return i.Member != nil && hasAdministrator(i.Member.Permissions)
}

func handleSetup(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !memberIsAdmin(i) {
		respond(s, i, "監視チャンネルの設定には管理者権限が必要です", true)
		return
	}
	board, prev, err := setupGuild(i.GuildID, i.ChannelID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "監視チャンネルの設定に失敗: %v\n", err)
		respond(s, i, "監視チャンネルの設定に失敗しました", true)
		return
	}
	respond(s, i, formatSetup(i.ChannelID, prev, board), false)
}

func handleUnwatch(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !memberIsAdmin(i) {
		respond(s, i, "監視チャンネルの解除には管理者権限が必要です", true)
		return
	}
	cleared, err := unwatchGuild(i.GuildID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "監視チャンネルの解除に失敗: %v\n", err)
		respond(s, i, "監視チャンネルの解除に失敗しました", true)
		return
	}
	if !cleared {
		respond(s, i, "監視チャンネルは設定されていません", true)
		return
	}
	respond(s, i, "監視チャンネルを解除しました（ボードのデータは残っています）", false)
}

// cloneChannelData renders the create-data that recreates a
// channel as it was: same name, topic, category, position,
// permission overwrites, slowmode and NSFW flag.
func cloneChannelData(ch *discordgo.Channel) discordgo.GuildChannelCreateData {
	return discordgo.GuildChannelCreateData{
		Name:                 ch.Name,
		Type:                 ch.Type,
		Topic:                ch.Topic,
		Bitrate:              ch.Bitrate,
		UserLimit:            ch.UserLimit,
		RateLimitPerUser:     ch.RateLimitPerUser,
		Position:             ch.Position,
		PermissionOverwrites: ch.PermissionOverwrites,
		ParentID:             ch.ParentID,
		NSFW:                 ch.NSFW,
	}
}

// handleNuke recreates the watched channel: it creates a clone,
// re-points the watch at the clone BEFORE deleting the original
// (so the watch is never detached, even if the bot dies midway),
// announces itself in the new channel, then deletes the old one.
// The board file and all other guild settings are untouched —
// only the messages and threads in the old channel are lost.
// Admin-only, and only usable inside the watched channel itself
// so it cannot be fired at a channel by mistake.
func handleNuke(s *discordgo.Session, i *discordgo.InteractionCreate, st guildSettings) {
	if !memberIsAdmin(i) {
		respond(s, i, "チャンネルの作り直しには管理者権限が必要です", true)
		return
	}
	if i.ChannelID != st.ChannelID {
		respond(s, i, "監視チャンネルの中で実行してください", true)
		return
	}
	// The original channel is about to disappear, so defer
	// ephemerally and report the result in the NEW channel.
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "nukeの応答遅延に失敗: %v\n", err)
		return
	}
	old, err := s.Channel(st.ChannelID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nuke: 元チャンネルの取得に失敗: %v\n", err)
		followup(s, i, "元チャンネルの情報を取得できず、中止しました")
		return
	}
	newCh, err := s.GuildChannelCreateComplex(i.GuildID, cloneChannelData(old))
	if err != nil {
		fmt.Fprintf(os.Stderr, "nuke: チャンネルの作成に失敗: %v\n", err)
		followup(s, i, "新しいチャンネルの作成に失敗し、中止しました（ボットにチャンネルの管理権限があるか確認してください）")
		return
	}
	if _, _, err := setupGuild(i.GuildID, newCh.ID); err != nil {
		fmt.Fprintf(os.Stderr, "nuke: 監視の引き継ぎに失敗: %v\n", err)
		// Roll back: delete the clone, the watch still points at
		// the original channel.
		if _, derr := s.ChannelDelete(newCh.ID); derr != nil {
			fmt.Fprintf(os.Stderr, "nuke: 引き継ぎ失敗後のクローン削除にも失敗: %v\n", derr)
		}
		followup(s, i, "監視設定の引き継ぎに失敗し、中止しました")
		return
	}
	by := ""
	if i.Member != nil && i.Member.User != nil {
		by = "（実行: " + i.Member.User.Username + "）"
	}
	if _, err := s.ChannelMessageSend(newCh.ID, "チャンネルを作り直しました"+by+"。ここが新しい監視チャンネルです。ここに書かれたメッセージは課題として起票されます（ボードのデータはそのまま残っています）"); err != nil {
		fmt.Fprintf(os.Stderr, "nuke: 新チャンネルへの通知に失敗: %v\n", err)
	}
	if _, err := s.ChannelDelete(old.ID); err != nil {
		fmt.Fprintf(os.Stderr, "nuke: 元チャンネルの削除に失敗: %v\n", err)
		if _, serr := s.ChannelMessageSend(newCh.ID, "元のチャンネル <#"+old.ID+"> の削除に失敗しました。手動で消してください（監視はすでにこのチャンネルに移っています）"); serr != nil {
			fmt.Fprintf(os.Stderr, "nuke: 削除失敗の通知にも失敗: %v\n", serr)
		}
	}
}

// handleGHLink links the guild's board to a GitHub repository.
// Issues filed afterwards are forwarded to that repository, and
// close/open syncs. Admin-only (also declared on the command).
// The app must be installed on the repository by its owner first;
// without an installation the link is refused with the install URL.
func handleGHLink(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !memberIsAdmin(i) {
		respond(s, i, "管理者権限が必要です", true)
		return
	}
	opts := make(map[string]*discordgo.ApplicationCommandInteractionDataOption, len(i.ApplicationCommandData().Options))
	for _, o := range i.ApplicationCommandData().Options {
		opts[o.Name] = o
	}
	opt, ok := opts["repo"]
	if !ok {
		respond(s, i, "リポジトリを指定してください", true)
		return
	}
	repoRef := strings.TrimSpace(opt.StringValue())
	owner, repo, ok := parseRepoRef(repoRef)
	if !ok {
		respond(s, i, "リポジトリは owner/repo の形式で指定してください", true)
		return
	}
	if ghApp == nil {
		respond(s, i, "GitHub連携がサーバー側で有効になっていません", true)
		return
	}
	installed, err := ghApp.installed(owner, repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHubインストール確認に失敗 (%s): %v\n", repoRef, err)
		respond(s, i, "GitHub側の確認に失敗しました", true)
		return
	}
	if !installed {
		respond(s, i, fmt.Sprintf("%s には IssuEEE-bot がまだインストールされていません。リポジトリの管理者がここからインストールしてください: %s", repoRef, ghAppInstallURL), true)
		return
	}
	baseline, err := ghApp.maxIssueNumber(owner, repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHubベースラインの取得に失敗 (%s): %v\n", repoRef, err)
		baseline = 0
	}
	mu.Lock()
	st, exists := cfg.get(i.GuildID)
	if !exists {
		st = guildSettings{BoardPath: boardPathFor(cfg, boardsDir, i.GuildID)}
	}
	st.GitHubRepo = repoRef
	st.GitHubBaseline = baseline
	err = cfg.put(i.GuildID, st)
	board := st.BoardPath
	mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "設定の保存に失敗: %v\n", err)
		respond(s, i, "設定の保存に失敗しました", true)
		return
	}
	msg := fmt.Sprintf("GitHubリポジトリ %s を紐付けました。これから起票される課題は GitHub Issues にも転送され、close/open が同期します", repoRef)
	if n := backfillGuild(i.GuildID, board); n > 0 {
		msg += fmt.Sprintf("（既存のopen課題 %d件も転送しました）", n)
	}
	respond(s, i, msg, false)
}

// handleGHUnlink removes the guild's GitHub repository link.
// Admin-only (also declared on the command).
func handleGHUnlink(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !memberIsAdmin(i) {
		respond(s, i, "管理者権限が必要です", true)
		return
	}
	mu.Lock()
	st, exists := cfg.get(i.GuildID)
	had := exists && st.GitHubRepo != ""
	if exists {
		st.GitHubRepo = ""
		if err := cfg.put(i.GuildID, st); err != nil {
			fmt.Fprintf(os.Stderr, "設定の保存に失敗: %v\n", err)
		}
	}
	mu.Unlock()
	if !had {
		respond(s, i, "GitHubリポジトリは紐付けられていません", true)
		return
	}
	respond(s, i, "GitHubリポジトリの紐付けを解除しました", false)
}

// handleFileMessage files the message a member picked with the
// "IssuEEEで起票" message context-menu command. It works on any
// message in the guild (not just the watched channel): the text
// goes through the same notation extraction as a watched-channel
// message, the issue's discussion thread opens on the original
// message, and the filing is forwarded to GitHub like /add.
func handleFileMessage(s *discordgo.Session, i *discordgo.InteractionCreate, st guildSettings) {
	data := i.ApplicationCommandData()
	var msg *discordgo.Message
	if data.Resolved != nil {
		msg = data.Resolved.Messages[data.TargetID]
	}
	if msg == nil {
		respond(s, i, "対象のメッセージが取得できませんでした", true)
		return
	}
	content := strings.TrimSpace(msg.Content)
	if content == "" {
		respond(s, i, "本文のないメッセージは起票できません", true)
		return
	}
	text, urgency, urgencySet, score, tags := extractNotations(flatten(content))
	num, dups, err := fileIssue(st.BoardPath, text, urgency, score, tags)
	if err != nil {
		fmt.Fprintf(os.Stderr, "起票に失敗: %v\n", err)
		respond(s, i, "起票に失敗しました", true)
		return
	}
	recordMessage(st.BoardPath, num, msg.ChannelID, msg.ID)
	startIssueThread(s, st.BoardPath, msg.ChannelID, msg.ID, num, text)
	out := formatAdded(num, urgency, urgencySet, score, tags) + formatDupWarning(dups)
	if ghNum := forwardCreate(i.GuildID, st.BoardPath, entry{isIssue: true, num: num, urgency: urgency, score: score, tags: tags, text: text}); ghNum > 0 {
		if repoRef, ok := ghRepoFor(i.GuildID); ok {
			out += fmt.Sprintf("（GitHub %s#%d にも転送しました）", repoRef, ghNum)
		}
	}
	respond(s, i, out, false)
	refreshPresence(s)
}

func onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	data := i.ApplicationCommandData()

	// DMでは使えない（ギルド専用）。
	if i.GuildID == "" {
		respond(s, i, "このボットはサーバー内でのみ使えます", true)
		return
	}

	switch data.Name {
	case "setup":
		handleSetup(s, i)
		return
	case "unwatch":
		handleUnwatch(s, i)
		return
	case "ghlink":
		handleGHLink(s, i)
		return
	case "ghunlink":
		handleGHUnlink(s, i)
		return
	case "help":
		respond(s, i, helpText, true)
		return
	}

	// ここから先は課題操作。ギルドの設定が要る。
	st, ok := resolveGuild(i.GuildID)
	if !ok {
		respond(s, i, "まず管理者が /setup で監視チャンネルを設定してください", true)
		return
	}
	board := st.BoardPath

	opts := make(map[string]*discordgo.ApplicationCommandInteractionDataOption, len(data.Options))
	for _, o := range data.Options {
		opts[o.Name] = o
	}

	switch data.Name {
	case "IssuEEEで起票":
		handleFileMessage(s, i, st)
		return
	case "verify":
		handleVerify(s, i, st)
		return
	case "nuke":
		handleNuke(s, i, st)
		return
	case "eee":
		handleEEE(s, i, board)
		return
	case "add":
		opt, ok := opts["content"]
		if !ok {
			respond(s, i, "内容が指定されていません", true)
			return
		}
		text := flatten(opt.StringValue())
		if text == "" {
			respond(s, i, "内容が空のため起票できませんでした", true)
			return
		}
		var score *float64
		if o, ok := opts["score"]; ok {
			v := o.FloatValue()
			if v < 0 || v > 10 {
				respond(s, i, "S-Scoreは0.0〜10.0の範囲で指定してください", true)
				return
			}
			score = &v
		}
		urgency, urgencySet := "低", false
		if o, ok := opts["urgency"]; ok {
			switch u := o.StringValue(); u {
			case "無", "低", "高":
				urgency, urgencySet = u, true
			default:
				respond(s, i, "緊急性は 無 / 低 / 高 のいずれかで指定してください", true)
				return
			}
		}
		var tags []string
		if o, ok := opts["tags"]; ok {
			tags = parseTags(o.StringValue())
		}
		num, dups, err := fileIssue(board, text, urgency, score, tags)
		if err != nil {
			fmt.Fprintf(os.Stderr, "起票に失敗: %v\n", err)
			respond(s, i, "起票に失敗しました", true)
			return
		}
		msg := formatAdded(num, urgency, urgencySet, score, tags) + formatDupWarning(dups)
		if ghNum := forwardCreate(i.GuildID, board, entry{isIssue: true, num: num, urgency: urgency, score: score, tags: tags, text: text}); ghNum > 0 {
			if repoRef, ok := ghRepoFor(i.GuildID); ok {
				msg += fmt.Sprintf("（GitHub %s#%d にも転送しました）", repoRef, ghNum)
			}
		}
		respond(s, i, msg, false)
		if respMsg, err := s.InteractionResponse(i.Interaction); err == nil && respMsg != nil {
			recordMessage(board, num, respMsg.ChannelID, respMsg.ID)
			startIssueThread(s, board, respMsg.ChannelID, respMsg.ID, num, text)
		}
		refreshPresence(s)

	case "list":
		issues, err := listOpen(board)
		if err != nil {
			fmt.Fprintf(os.Stderr, "一覧の取得に失敗: %v\n", err)
			respond(s, i, "一覧の取得に失敗しました", true)
			return
		}
		tag, query := "", ""
		if o, ok := opts["tag"]; ok {
			tag = strings.TrimSpace(o.StringValue())
		}
		if o, ok := opts["query"]; ok {
			query = o.StringValue()
		}
		if tag != "" || query != "" {
			var filtered []entry
			for _, e := range issues {
				if tag != "" && !hasTag(e, tag) {
					continue
				}
				if matchQuery(e, query) {
					filtered = append(filtered, e)
				}
			}
			issues = filtered
		}
		chunks := formatList(issues)
		respond(s, i, chunks[0], false)
		for _, c := range chunks[1:] {
			followup(s, i, c)
		}

	case "search":
		query := ""
		if o, ok := opts["query"]; ok {
			query = o.StringValue()
		}
		tag := ""
		if o, ok := opts["tag"]; ok {
			tag = strings.TrimSpace(o.StringValue())
		}
		issues, err := searchBoard(board, query, tag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "検索に失敗: %v\n", err)
			respond(s, i, "検索に失敗しました", true)
			return
		}
		chunks := formatSearch(issues)
		respond(s, i, chunks[0], false)
		for _, c := range chunks[1:] {
			followup(s, i, c)
		}

	case "close", "open":
		opt, ok := opts["number"]
		if !ok {
			respond(s, i, "番号が指定されていません", true)
			return
		}
		nums, bad := parseNumberList(opt.StringValue())
		if bad != "" || len(nums) == 0 {
			respond(s, i, fmt.Sprintf("番号の形式が違います: %s（例: 1,2,3）", opt.StringValue()), true)
			return
		}
		status := "closed"
		if data.Name == "open" {
			status = "open"
		}
		var lines []string
		anyFound := false
		for _, num := range nums {
			before, existed, _ := getEntry(board, num)
			found, err := changeStatus(board, num, status)
			if err != nil {
				fmt.Fprintf(os.Stderr, "状態変更に失敗: %v\n", err)
				respond(s, i, "状態の変更に失敗しました", true)
				return
			}
			lines = append(lines, formatStatusChanged(num, status, found))
			if found {
				anyFound = true
				updateReaction(s, board, num, status)
				// 状態が実際に変わったときだけ、議論スレッドにも
				// データ形式で通知する(closeはアーカイブ前に送る)。
				changed := existed && before.status != status
				if changed && status == "closed" {
					syncForumTags(s, board, num, status, "")
					announceThreadStatus(s, board, num, status)
				}
				updateThreadState(s, board, num, status)
				if changed && status == "open" {
					syncForumTags(s, board, num, status, "")
				}
				if changed && status == "open" {
					announceThreadStatus(s, board, num, status)
				}
				forwardState(i.GuildID, board, num, status)
			}
		}
		respond(s, i, strings.Join(lines, "\n"), !anyFound)
		if anyFound {
			refreshPresence(s)
		}

	case "score":
		numOpt, okNum := opts["number"]
		scoreOpt, okScore := opts["score"]
		if !okNum || !okScore {
			respond(s, i, "番号とスコアを指定してください", true)
			return
		}
		num := int(numOpt.IntValue())
		v := scoreOpt.FloatValue()
		var score *float64 // nil = clear
		switch {
		case v == -1:
			// clear the score
		case 0 <= v && v <= 10:
			score = &v
		default:
			respond(s, i, "S-Scoreは0.0〜10.0（外す場合は -1）で指定してください", true)
			return
		}
		found, err := changeScore(board, num, score)
		if err != nil {
			fmt.Fprintf(os.Stderr, "スコア変更に失敗: %v\n", err)
			respond(s, i, "スコアの変更に失敗しました", true)
			return
		}
		respond(s, i, formatScoreChanged(num, score, found), !found)
	}
}

var (
	regMu      sync.Mutex
	registered = map[string]bool{} // guilds whose commands are registered
)

// registerCommands bulk-overwrites the app's commands in one guild
// (instant propagation). Bulk overwrite also drops stale commands
// in that guild. Registration is remembered so Ready + GuildCreate
// firing for the same guild does not repeat the work; failures are
// not remembered, so a later event can retry.
func registerCommands(dg *discordgo.Session, appID, guildID string) {
	regMu.Lock()
	done := registered[guildID]
	regMu.Unlock()
	if done {
		return
	}
	if _, err := dg.ApplicationCommandBulkOverwrite(appID, guildID, commands); err != nil {
		fmt.Fprintf(os.Stderr, "警告: スラッシュコマンドの登録に失敗 (guild %s): %v\n", guildID, err)
		return
	}
	regMu.Lock()
	registered[guildID] = true
	regMu.Unlock()
	fmt.Printf("スラッシュコマンドをギルド %s に登録しました\n", guildID)
}

// onReady registers commands in every guild the bot belongs to,
// plus the env home guild (which may not be a member guild anymore,
// or may not be listed), and sets the presence to the current open
// count.
func onReady(s *discordgo.Session, r *discordgo.Ready) {
	if r.User == nil {
		fmt.Fprintln(os.Stderr, "警告: ボットユーザー情報を取得できず、スラッシュコマンドを登録できませんでした")
		return
	}
	seen := map[string]bool{}
	for _, g := range r.Guilds {
		if g == nil || g.ID == "" || seen[g.ID] {
			continue
		}
		seen[g.ID] = true
		registerCommands(s, r.User.ID, g.ID)
	}
	if envGuildID != "" && !seen[envGuildID] {
		registerCommands(s, r.User.ID, envGuildID)
	}
	refreshPresence(s)
}

// onGuildCreate registers commands in a guild the bot joins while
// running (it also fires for every guild at startup; registerCommands
// dedupes).
func onGuildCreate(s *discordgo.Session, g *discordgo.GuildCreate) {
	if g.Guild == nil || g.ID == "" {
		return
	}
	if s.State == nil || s.State.User == nil {
		return
	}
	registerCommands(s, s.State.User.ID, g.ID)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	// issueee-bot genkey: Bot連携APIキーを1つ生成して表示するだけ。
	// 表示されたキーはその場で環境変数へ入れること（ログやチャットに残さない）。
	if len(os.Args) > 1 && os.Args[1] == "genkey" {
		key, err := generateAPIKey()
		if err != nil {
			fmt.Fprintf(os.Stderr, "エラー: キーを生成できませんでした: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(key)
		return
	}
	restoreStateSeed()
	token := os.Getenv("DISCORD_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "エラー: 環境変数 DISCORD_TOKEN が設定されていません")
		os.Exit(1)
	}
	configPath := envOr("ISSUEEE_CONFIG", "guilds.json")
	boardsDir = envOr("ISSUEEE_BOARDS_DIR", "boards")
	envGuildID = os.Getenv("ISSUEEE_GUILD_ID")

	cfg = loadConfig(configPath)
	// Legacy migration: seed the env home guild (with the exact
	// existing board file) if it has no config entry yet.
	homeBoard := envOr("ISSUEEE_FILE", "issues.eee")
	if seedHomeGuild(cfg, envGuildID, os.Getenv("ISSUEEE_CHANNEL_ID"), homeBoard) {
		if err := cfg.save(); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 設定ファイル %s の保存に失敗: %v\n", configPath, err)
		} else {
			fmt.Printf("env設定からギルド %s を移行しました（channel %s / board %s）\n",
				envGuildID, os.Getenv("ISSUEEE_CHANNEL_ID"), homeBoard)
		}
	}

	// GitHub連携（任意）: App ID と秘密鍵が揃っているときだけ有効。
	if appID := ghAppIDFromEnv(); appID > 0 {
		keyPath := envOr("ISSUEEE_GH_KEY", "github-app-key.pem")
		if c, err := loadGHClient(appID, keyPath); err != nil {
			fmt.Fprintf(os.Stderr, "警告: GitHub連携を無効化します（鍵 %s を読めません）: %v\n", keyPath, err)
		} else {
			ghApp = c
			fmt.Printf("GitHub連携: 有効 (App ID %d)\n", appID)
		}
	}

	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "エラー: セッションを作成できません: %v\n", err)
		os.Exit(1)
	}
	// MessageContent is a privileged intent, needed only so plain
	// messages in watched channels can be read and filed. It must
	// also be enabled in the Discord Developer Portal
	// (Bot -> Privileged Gateway Intents). Slash commands do not need it.
	dg.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsMessageContent
	dg.AddHandler(onMessage)
	dg.AddHandler(onForumThreadCreate)
	dg.AddHandler(onInteraction)
	dg.AddHandler(onReady)
	dg.AddHandler(onGuildCreate)
	if err := dg.Open(); err != nil {
		fmt.Fprintf(os.Stderr, "エラー: Discordに接続できません: %v\n", err)
		os.Exit(1)
	}
	defer dg.Close()

	user := ""
	if dg.State != nil && dg.State.User != nil {
		user = " @" + dg.State.User.Username
	}
	fmt.Printf("IssuEEE bot 起動%s / config %s / boards %s / 設定済みギルド %d件\n",
		user, configPath, boardsDir, len(cfg.guilds))
	fmt.Println("Ctrl+C で終了")

	discordSession = dg
	go pollLoop(dg)
	go digestLoop(dg)
	go pollVerifyGrants(dg)
	go healthLoop(dg)
	go startAPIServer()

	sc := make(chan os.Signal, 1)
	signal.Notify(sc, syscall.SIGINT, syscall.SIGTERM)
	<-sc
}
