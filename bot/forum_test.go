package main

import (
	"os"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestForumChannelIDs(t *testing.T) {
	os.Unsetenv("ISSUEEE_FORUM_CHANNEL_IDS")
	if !forumChannelIDs()[defaultForumChannelID] {
		t.Fatal("未設定では既定フォーラムが有効なはず")
	}
	t.Setenv("ISSUEEE_FORUM_CHANNEL_IDS", "none")
	if len(forumChannelIDs()) != 0 {
		t.Fatal("noneで無効になるはず")
	}
	t.Setenv("ISSUEEE_FORUM_CHANNEL_IDS", " 111, 222 ")
	ids := forumChannelIDs()
	if !ids["111"] || !ids["222"] || ids[defaultForumChannelID] {
		t.Fatalf("カンマ区切りが読めていない: %v", ids)
	}
}

func TestForumIssueText(t *testing.T) {
	got := forumIssueText("Wi-Fiが繋がりません", "機種はX205Tです。\n認証で失敗します。")
	want := "[質問・サポート] Wi-Fiが繋がりません: 機種はX205Tです。 認証で失敗します。"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := forumIssueText("タイトルだけ", ""); got != "[質問・サポート] タイトルだけ" {
		t.Fatalf("本文なし: %q", got)
	}
	long := forumIssueText("題", strings.Repeat("あ", 600))
	if len([]rune(long)) > 501 {
		t.Fatalf("長すぎる: %d", len([]rune(long)))
	}
}

func TestDesiredForumStatusTag(t *testing.T) {
	cases := []struct{ status, reason, want string }{
		{"closed", "解決を確認いたしました", "解決済み"},
		{"closed", "", "解決済み"},
		{"closed", "次回バージョンで修正いたします", "次回バージョンで修正"},
		{"closed", "修正予定なしのため", "修正予定なし"},
		{"closed", "#3 の重複のため", ""},
		{"closed", "ミス起票のため", ""},
		{"open", "", ""},
	}
	for _, c := range cases {
		if got := desiredForumStatusTag(c.status, c.reason); got != c.want {
			t.Errorf("desiredForumStatusTag(%q,%q)=%q want %q", c.status, c.reason, got, c.want)
		}
	}
}

func TestMergeForumAppliedTags(t *testing.T) {
	available := []discordgo.ForumTag{
		{ID: "1", Name: "質問"}, {ID: "2", Name: "不具合"}, {ID: "3", Name: "導入"},
		{ID: "4", Name: "解決済み", Moderated: true},
		{ID: "5", Name: "次回バージョンで修正", Moderated: true},
		{ID: "6", Name: "修正予定なし", Moderated: true},
	}
	// close: 分類を残して解決済みを付ける
	got, changed := mergeForumAppliedTags(available, []string{"2"}, "解決済み")
	if !changed || strings.Join(got, ",") != "2,4" {
		t.Fatalf("close: %v changed=%v", got, changed)
	}
	// 状態の付け替え
	got, changed = mergeForumAppliedTags(available, []string{"2", "5"}, "解決済み")
	if !changed || strings.Join(got, ",") != "2,4" {
		t.Fatalf("付け替え: %v changed=%v", got, changed)
	}
	// open: 状態タグを外す
	got, changed = mergeForumAppliedTags(available, []string{"2", "4"}, "")
	if !changed || strings.Join(got, ",") != "2" {
		t.Fatalf("open: %v changed=%v", got, changed)
	}
	// 変化なし
	got, changed = mergeForumAppliedTags(available, []string{"2", "4"}, "解決済み")
	if changed || strings.Join(got, ",") != "2,4" {
		t.Fatalf("変化なし: %v changed=%v", got, changed)
	}
}

func TestForumTagNamesAndCategory(t *testing.T) {
	available := []discordgo.ForumTag{{ID: "1", Name: "質問"}, {ID: "2", Name: "不具合"}}
	names := forumTagNames(available, []string{"2", "999"})
	if len(names) != 1 || names[0] != "不具合" {
		t.Fatalf("names=%v", names)
	}
	if forumCategoryOf(names) != "不具合" || forumCategoryOf([]string{"解決済み"}) != "" {
		t.Fatal("分類判定が違う")
	}
}

func TestForumFiledMessage(t *testing.T) {
	msg := forumFiledMessage(7, "不具合")
	for _, want := range []string{"自動起票いたしました", `"event": "forum.issue.filed"`, `"issue": "#7"`, `"category": "不具合"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %q", want, msg)
		}
	}
}
