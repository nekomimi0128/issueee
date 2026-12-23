package main

// Background loops: the GitHub sync poller (reverse sync +
// GitHub-side filing import) and the morning digest. Both are
// best-effort — failures are logged and retried next round.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

var jst = time.FixedZone("JST", 9*60*60)

// ---------- GitHub sync poller ----------

// ghSync tracks one linked repository's poll position.
type ghSync struct {
	lastPoll time.Time
}

var ghSyncs = map[string]*ghSync{} // by "owner/repo"

// syncGuilds snapshots the guilds that have a repository linked.
func syncGuilds() []struct {
	ID string
	St guildSettings
} {
	mu.Lock()
	defer mu.Unlock()
	var out []struct {
		ID string
		St guildSettings
	}
	for id, st := range cfg.guilds {
		if st.GitHubRepo != "" {
			out = append(out, struct {
				ID string
				St guildSettings
			}{id, st})
		}
	}
	return out
}

// pollLoop periodically mirrors GitHub-side changes into the
// boards. The first poll looks back 24h; board state is the
// dedupe record, so re-applying a change is a no-op.
func pollLoop(s *discordgo.Session) {
	mins, err := strconv.Atoi(envOr("ISSUEEE_GH_POLL_MINUTES", "5"))
	if err != nil || mins <= 0 {
		fmt.Println("GitHub同期ポーリング: 無効")
		return
	}
	fmt.Printf("GitHub同期ポーリング: %d分間隔\n", mins)
	t := time.NewTicker(time.Duration(mins) * time.Minute)
	defer t.Stop()
	for range t.C {
		for _, g := range syncGuilds() {
			pollGuild(s, g.ID, g.St)
		}
	}
}

func pollGuild(s *discordgo.Session, guildID string, st guildSettings) {
	if ghApp == nil {
		return
	}
	owner, repo, ok := parseRepoRef(st.GitHubRepo)
	if !ok {
		return
	}
	key := owner + "/" + repo
	sy, ok := ghSyncs[key]
	if !ok {
		sy = &ghSync{lastPoll: time.Now().Add(-24 * time.Hour)}
		ghSyncs[key] = sy
	}
	items, err := ghApp.listIssues(owner, repo, sy.lastPoll)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHub同期に失敗 (%s): %v\n", key, err)
		return
	}
	sy.lastPoll = time.Now()

	mu.Lock()
	entries, err := loadOrEmpty(st.BoardPath)
	mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "同期用ボード読み込みに失敗 (%s): %v\n", st.BoardPath, err)
		return
	}
	byGH := map[int]entry{}
	for _, e := range entries {
		if e.isIssue && e.gh > 0 {
			byGH[e.gh] = e
		}
	}
	// Oldest first, so imports get board numbers in GitHub order.
	sort.Slice(items, func(i, j int) bool { return items[i].Number < items[j].Number })
	for _, it := range items {
		if it.PullRequest != nil {
			continue
		}
		if e, known := byGH[it.Number]; known {
			if e.status != it.State {
				applyGitHubState(s, guildID, st, e, it)
			}
			continue
		}
		if it.Number > st.GitHubBaseline && it.State == "open" {
			importGitHubIssue(s, guildID, st, it)
		}
	}
}

// applyGitHubState mirrors one issue's GitHub state into the
// board, its ✅ reaction and thread, and announces it.
func applyGitHubState(s *discordgo.Session, guildID string, st guildSettings, e entry, it ghIssueItem) {
	found, err := changeStatus(st.BoardPath, e.num, it.State)
	if err != nil || !found {
		if err != nil {
			fmt.Fprintf(os.Stderr, "GitHub状態の反映に失敗 (#%d): %v\n", e.num, err)
		}
		return
	}
	updateReaction(s, st.BoardPath, e.num, it.State)
	if it.State == "closed" {
		syncForumTags(s, st.BoardPath, e.num, it.State, "")
	}
	updateThreadState(s, st.BoardPath, e.num, it.State)
	if it.State == "open" {
		syncForumTags(s, st.BoardPath, e.num, it.State, "")
	}
	refreshPresence(s)
	if st.ChannelID == "" {
		return
	}
	verb := "再オープン"
	if it.State == "closed" {
		verb = "close"
	}
	msg := fmt.Sprintf("GitHub側で #%d「%s」が%sされました（IssuEEE #%d に反映）", it.Number, it.Title, verb, e.num)
	if _, err := s.ChannelMessageSend(st.ChannelID, msg); err != nil {
		fmt.Fprintf(os.Stderr, "同期通知の送信に失敗: %v\n", err)
	}
}

// importGitHubIssue files an issue that was created on GitHub
// into the board and announces it in the watched channel, with a
// discussion thread on the announcement.
func importGitHubIssue(s *discordgo.Session, guildID string, st guildSettings, it ghIssueItem) {
	title := flatten(it.Title)
	num, _, err := fileIssue(st.BoardPath, title, "低", nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHub課題の取り込みに失敗 (GH #%d): %v\n", it.Number, err)
		return
	}
	if _, err := changeGH(st.BoardPath, num, it.Number); err != nil {
		fmt.Fprintf(os.Stderr, "取り込みのGH書き戻しに失敗 (GH #%d): %v\n", it.Number, err)
	}
	refreshPresence(s)
	if st.ChannelID == "" {
		return
	}
	msg := fmt.Sprintf("GitHubで新しい課題 #%d「%s」が起票されました（IssuEEE #%d として取り込み）", it.Number, title, num)
	sent, err := s.ChannelMessageSend(st.ChannelID, msg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "取り込み通知の送信に失敗: %v\n", err)
		return
	}
	recordMessage(st.BoardPath, num, st.ChannelID, sent.ID)
	startIssueThread(s, st.BoardPath, st.ChannelID, sent.ID, num, title)
}

// ---------- Morning digest ----------

// digestStatePath is where the last digest date is remembered.
func digestStatePath() string {
	return envOr("ISSUEEE_DIGEST_STATE", "digest-state.json")
}

func digestLastDate() string {
	b, err := os.ReadFile(digestStatePath())
	if err != nil {
		return ""
	}
	var st struct {
		Date string `json:"date"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	return st.Date
}

func digestSaveDate(date string) {
	_ = os.WriteFile(digestStatePath(), []byte(fmt.Sprintf("{\"date\": %q}\n", date)), 0644)
}

// sortForDigest orders issues by S-Score (highest first, no
// score last), then by number.
func sortForDigest(issues []entry) {
	sort.SliceStable(issues, func(i, j int) bool {
		si, sj := -1.0, -1.0
		if issues[i].score != nil {
			si = *issues[i].score
		}
		if issues[j].score != nil {
			sj = *issues[j].score
		}
		if si != sj {
			return si > sj
		}
		return issues[i].num < issues[j].num
	})
}

// formatDigest renders the morning digest message(s).
func formatDigest(issues []entry) []string {
	if len(issues) == 0 {
		return nil
	}
	sorted := append([]entry(nil), issues...)
	sortForDigest(sorted)
	lines := []string{fmt.Sprintf("おはようございます。openな課題は %d 件です（S高い順）", len(sorted))}
	for _, e := range sorted {
		lines = append(lines, formatListLine(e))
	}
	return chunkLines(lines)
}

// digestLoop posts the digest once a day at ISSUEEE_DIGEST_TIME
// (JST, default 08:00) to every watched channel.
func digestLoop(s *discordgo.Session) {
	target := envOr("ISSUEEE_DIGEST_TIME", "08:00")
	fmt.Printf("朝ダイジェスト: 毎日 %s (JST)\n", target)
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for range t.C {
		now := time.Now().In(jst)
		if now.Format("15:04") < target {
			continue
		}
		today := now.Format("2006-01-02")
		if digestLastDate() == today {
			continue
		}
		digestSaveDate(today) // save first: a crash must not double-post
		for _, g := range watchedGuilds() {
			issues, err := listOpen(g.St.BoardPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ダイジェストの取得に失敗 (%s): %v\n", g.St.BoardPath, err)
				continue
			}
			for _, chunk := range formatDigest(issues) {
				if _, err := s.ChannelMessageSend(g.St.ChannelID, chunk); err != nil {
					fmt.Fprintf(os.Stderr, "ダイジェストの送信に失敗: %v\n", err)
				}
			}
		}
	}
}

// watchedGuilds snapshots the guilds with a watched channel.
func watchedGuilds() []struct {
	ID string
	St guildSettings
} {
	mu.Lock()
	defer mu.Unlock()
	var out []struct {
		ID string
		St guildSettings
	}
	for id, st := range cfg.guilds {
		if st.ChannelID != "" {
			out = append(out, struct {
				ID string
				St guildSettings
			}{id, st})
		}
	}
	return out
}

// parseNumberList parses "1,2,3" (also 、 and spaces) into issue
// numbers. bad holds the first token that is not a valid number.
func parseNumberList(s string) (nums []int, bad string) {
	seen := map[int]bool{}
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '、' || r == ' ' || r == '　'
	}) {
		n, err := strconv.Atoi(tok)
		if err != nil || n <= 0 {
			return nil, tok
		}
		if !seen[n] {
			seen[n] = true
			nums = append(nums, n)
		}
	}
	return nums, ""
}
