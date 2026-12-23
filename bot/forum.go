package main

// 質問・サポートフォーラムとIssuEEEの統合。
//
// フォーラムへの新規投稿をそのままIssuEEEへ自動起票し、
// フォーラムのスレッド自体を議論スレッドとして紐付ける。
// これでフォーラム投稿は課題報告チャンネル起票と同じ扱いになり、
// Museの自動対応・!issueee連携コマンド・自動closeがそのまま使える。
// 状態が変わったらフォーラムの状態タグ(解決済み等)へも反映する。
//
// 課題報告チャンネルは消さず、短い速報の起票口として残す。
// フォーラムは質問・不具合・導入の正面入口、課題報告は開発側の
// メモと速報、という分担にする。

import (
	"fmt"
	"os"
	"strings"

	"github.com/bwmarrin/discordgo"
)

// defaultForumChannelID is 34OS公式「質問・サポート」フォーラム。
const defaultForumChannelID = "1575682647458582528"

// forumStatusTags are the moderated status tags. At most one applies.
var forumStatusTags = []string{"解決済み", "次回バージョンで修正", "修正予定なし"}

// forumCategoryTags are the tags the poster picks.
var forumCategoryTags = []string{"質問", "不具合", "導入"}

// forumChannelIDs parses ISSUEEE_FORUM_CHANNEL_IDS (comma separated).
// Unset means the default 質問・サポート forum; "none" disables the
// forum integration entirely.
func forumChannelIDs() map[string]bool {
	raw := os.Getenv("ISSUEEE_FORUM_CHANNEL_IDS")
	if strings.TrimSpace(raw) == "" {
		return map[string]bool{defaultForumChannelID: true}
	}
	ids := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	if len(ids) == 1 && ids["none"] {
		return map[string]bool{}
	}
	return ids
}

func isForumChannel(id string) bool {
	return forumChannelIDs()[id]
}

// forumTagNames maps applied tag IDs to names via the forum's
// available tags. Unknown IDs are dropped.
func forumTagNames(available []discordgo.ForumTag, applied []string) []string {
	byID := map[string]string{}
	for _, t := range available {
		byID[t.ID] = t.Name
	}
	var names []string
	for _, id := range applied {
		if name, ok := byID[id]; ok {
			names = append(names, name)
		}
	}
	return names
}

// forumIssueText renders a forum post as one board line:
// "[質問・サポート] <タイトル>: <本文>" flattened and capped.
func forumIssueText(title, body string) string {
	text := "[質問・サポート] " + flatten(title)
	if b := flatten(body); b != "" {
		text += ": " + b
	}
	if r := []rune(text); len(r) > 500 {
		text = string(r[:500]) + "…"
	}
	return text
}

// forumCategoryOf returns the category tag among names, or "".
func forumCategoryOf(names []string) string {
	for _, n := range names {
		for _, c := range forumCategoryTags {
			if n == c {
				return n
			}
		}
	}
	return ""
}

// desiredForumStatusTag decides which status tag a state change
// should leave on the forum post. "" means no status tag (open, or
// closed as duplicate / mistaken filing, which is not "解決済み").
func desiredForumStatusTag(status, reason string) string {
	if status != "closed" {
		return ""
	}
	for _, kw := range []string{"重複", "誤起票", "ミス起票", "間違"} {
		if strings.Contains(reason, kw) {
			return ""
		}
	}
	for _, tag := range []string{"次回バージョンで修正", "修正予定なし"} {
		if strings.Contains(reason, tag) {
			return tag
		}
	}
	return "解決済み"
}

// mergeForumAppliedTags computes the new applied tag IDs: keep
// non-status tags, drop old status tags, add the desired status tag
// if any. Capped at Discord's 5. Returns the new IDs and whether
// anything changed.
func mergeForumAppliedTags(available []discordgo.ForumTag, applied []string, desiredStatus string) ([]string, bool) {
	byName := map[string]string{}
	statusIDs := map[string]bool{}
	for _, t := range available {
		byName[t.Name] = t.ID
		for _, st := range forumStatusTags {
			if t.Name == st {
				statusIDs[t.ID] = true
			}
		}
	}
	var out []string
	for _, id := range applied {
		if statusIDs[id] {
			continue
		}
		out = append(out, id)
	}
	if desiredStatus != "" {
		if id, ok := byName[desiredStatus]; ok && len(out) < 5 {
			out = append(out, id)
		}
	}
	if len(out) > 5 {
		out = out[:5]
	}
	changed := len(out) != len(applied)
	if !changed {
		old := map[string]bool{}
		for _, id := range applied {
			old[id] = true
		}
		for _, id := range out {
			if !old[id] {
				changed = true
			}
		}
	}
	return out, changed
}

// forumFiledMessage announces the auto-filing inside the forum post.
func forumFiledMessage(num int, category string) string {
	pairs := [][2]string{
		{"event", "forum.issue.filed"},
		{"from", "質問・サポート"},
		{"to", "IssuEEE"},
		{"issue", fmt.Sprintf("#%d", num)},
		{"status", "open"},
	}
	if category != "" {
		pairs = append(pairs, [2]string{"category", category})
	}
	pairs = append(pairs,
		[2]string{"thread", "メンションなしで会話できます"},
		[2]string{"sync", "状態はフォーラムのタグへ反映いたします"},
	)
	return fmt.Sprintf("IssuEEEへ自動起票いたしました（#%d）。この投稿のまま管理いたします。\n", num) +
		dataBlock(pairs...)
}

// forumTagsUpdatedMessage reports a status-tag sync in the post.
func forumTagsUpdatedMessage(num int, before, after []string) string {
	return "フォーラムのタグへ状態を反映いたしました。\n" + dataBlock(
		[2]string{"event", "forum.tags.updated"},
		[2]string{"from", "IssuEEE"},
		[2]string{"to", "質問・サポート"},
		[2]string{"issue", fmt.Sprintf("#%d", num)},
		[2]string{"before", strings.Join(before, ",")},
		[2]string{"after", strings.Join(after, ",")},
	)
}

// recordForumPost remembers a forum post as an issue's filing
// message and discussion thread at once: the starter message is
// both. Save failures are logged, never fatal.
func recordForumPost(board string, num int, threadID, parentID string) {
	mu.Lock()
	defer mu.Unlock()
	ref := messageRef{
		ChannelID: threadID,
		MessageID: threadID, // forum starter message ID == thread ID
		ThreadID:  threadID,
		Forum:     true,
		ParentID:  parentID,
	}
	if err := msgMapFor(board).set(num, ref); err != nil {
		fmt.Fprintf(os.Stderr, "フォーラム投稿の紐付け保存に失敗 (#%d): %v\n", num, err)
	}
}

// onForumThreadCreate files a new 質問・サポート post into IssuEEE.
// Bot posts (the guide, Muse AI) and rejoin events are skipped, and
// a thread already recorded in the msgmap is never filed twice.
func onForumThreadCreate(s *discordgo.Session, t *discordgo.ThreadCreate) {
	if t.Channel == nil || !t.NewlyCreated {
		return
	}
	if !isForumChannel(t.ParentID) {
		return
	}
	if s.State != nil && s.State.User != nil && t.OwnerID == s.State.User.ID {
		return
	}
	st, ok := resolveGuild(t.GuildID)
	if !ok {
		return
	}
	if _, exists := lookupByThread(st.BoardPath, t.ID); exists {
		return
	}
	// 最初のメッセージ本文と作者を確認する。Bot投稿は起票しない。
	starter, err := s.ChannelMessage(t.ID, t.ID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "フォーラム投稿の本文取得に失敗 (thread %s): %v\n", t.ID, err)
		return
	}
	if starter.Author != nil && starter.Author.Bot {
		return
	}
	// 付けられたタグ名を引く(分類タグを課題タグへ引き継ぐ)。
	var tagNames []string
	if parent, err := s.Channel(t.ParentID); err == nil {
		tagNames = forumTagNames(parent.AvailableTags, t.AppliedTags)
	} else {
		fmt.Fprintf(os.Stderr, "フォーラムのタグ取得に失敗 (forum %s): %v\n", t.ParentID, err)
	}
	category := forumCategoryOf(tagNames)

	text, urgency, _, score, notationTags := extractNotations(forumIssueText(t.Name, starter.Content))
	tags := notationTags
	if category != "" {
		tags = mergeTags(tags, []string{category})
	}
	num, dups, err := fileIssue(st.BoardPath, text, urgency, score, tags)
	if err != nil {
		fmt.Fprintf(os.Stderr, "フォーラム投稿の起票に失敗 (thread %s): %v\n", t.ID, err)
		return
	}
	recordForumPost(st.BoardPath, num, t.ID, t.ParentID)
	msg := forumFiledMessage(num, category) + formatDupWarning(dups)
	if ghNum := forwardCreate(t.GuildID, st.BoardPath, entry{isIssue: true, num: num, urgency: urgency, score: score, tags: tags, text: text}); ghNum > 0 {
		if repoRef, ok := ghRepoFor(t.GuildID); ok {
			msg += fmt.Sprintf("\n（GitHub %s#%d にも転送いたしました）", repoRef, ghNum)
		}
	}
	if _, err := s.ChannelMessageSend(t.ID, msg); err != nil {
		fmt.Fprintf(os.Stderr, "フォーラム起票通知の送信に失敗 (#%d): %v\n", num, err)
	}
	refreshPresence(s)
	fmt.Printf("フォーラム投稿を起票しました: #%d thread %s\n", num, t.ID)
}

// syncForumTags mirrors an issue's status onto its forum post's
// status tag. No-op for issues not filed from the forum. Call it
// before archiving on close, so the edit is not refused.
func syncForumTags(s *discordgo.Session, board string, num int, status, reason string) {
	ref, ok := lookupMessage(board, num)
	if !ok || !ref.Forum || ref.ThreadID == "" {
		return
	}
	thread, err := s.Channel(ref.ThreadID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "フォーラム投稿の取得に失敗 (#%d): %v\n", num, err)
		return
	}
	parentID := ref.ParentID
	if parentID == "" {
		parentID = thread.ParentID
	}
	parent, err := s.Channel(parentID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "フォーラムの取得に失敗 (#%d): %v\n", num, err)
		return
	}
	desired := desiredForumStatusTag(status, reason)
	newApplied, changed := mergeForumAppliedTags(parent.AvailableTags, thread.AppliedTags, desired)
	if !changed {
		return
	}
	before := forumTagNames(parent.AvailableTags, thread.AppliedTags)
	if _, err := s.ChannelEditComplex(ref.ThreadID, &discordgo.ChannelEdit{
		AppliedTags: &newApplied,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "フォーラムタグの反映に失敗 (#%d): %v\n", num, err)
		return
	}
	after := forumTagNames(parent.AvailableTags, newApplied)
	if _, err := s.ChannelMessageSend(ref.ThreadID, forumTagsUpdatedMessage(num, before, after)); err != nil {
		fmt.Fprintf(os.Stderr, "フォーラムタグ反映通知の送信に失敗 (#%d): %v\n", num, err)
	}
}
