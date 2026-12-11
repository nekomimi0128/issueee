package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Web verification (CAPTCHA認証): a member opens the verify page
// hosted by the IssuEEE Worker, signs in with Discord OAuth, passes
// a Cloudflare Turnstile check, and the Worker grants the guild's
// configured role through the Discord API. The bot's part is only
// configuration: an admin runs /verify with a role to remember it,
// and /verify drops a panel message with a link button in the
// current channel. The base URL of the Worker can be overridden
// with ISSUEEE_VERIFY_BASE_URL.

const defaultVerifyBase = "https://issueee-linked-roles.nekomimi-0128.workers.dev"

func verifyBaseURL() string {
	return strings.TrimSuffix(envOr("ISSUEEE_VERIFY_BASE_URL", defaultVerifyBase), "/")
}

// verifyLink is the per-guild entry point of the web verification.
func verifyLink(guildID string) string {
	return verifyBaseURL() + "/verify?guild=" + guildID
}

// verifyPanel builds the panel message posted by /verify: a short
// explanation and a link button to the guild's verify page.
func verifyPanel(guildID string) *discordgo.MessageSend {
	return &discordgo.MessageSend{
		Content: "🔐 **認証**\nこのサーバーの認証済みメンバーになるには、下のボタンからWeb認証（CAPTCHA）を完了してください。",
		Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Style: discordgo.LinkButton,
						Label: "認証する",
						URL:   verifyLink(guildID),
					},
				},
			},
		},
	}
}

// handleVerify is the /verify command (admin-only). With a role
// option it remembers that role as the one web verification
// grants; in both cases it then posts the verify panel into the
// current channel. The bot needs the Manage Roles permission in
// the guild, and its own role must sit above the granted role —
// the actual granting is done by the Worker with the bot token,
// which Discord checks the same way.
func handleVerify(s *discordgo.Session, i *discordgo.InteractionCreate, st guildSettings) {
	if !memberIsAdmin(i) {
		respond(s, i, "管理者権限が必要です", true)
		return
	}
	data := i.ApplicationCommandData()
	roleID := st.VerifyRoleID
	for _, o := range data.Options {
		if o.Name == "role" {
			roleID = o.RoleValue(nil, "").ID
		}
	}
	if roleID == "" {
		respond(s, i, "先に /verify role:<付与するロール> で認証ロールを設定してください", true)
		return
	}
	if roleID != st.VerifyRoleID {
		st.VerifyRoleID = roleID
		mu.Lock()
		err := cfg.put(i.GuildID, st)
		mu.Unlock()
		if err != nil {
			fmt.Fprintf(os.Stderr, "認証ロールの保存に失敗: %v\n", err)
			respond(s, i, "認証ロールの保存に失敗しました", true)
			return
		}
	}
	if _, err := s.ChannelMessageSendComplex(i.ChannelID, verifyPanel(i.GuildID)); err != nil {
		fmt.Fprintf(os.Stderr, "認証パネルの投稿に失敗: %v\n", err)
		respond(s, i, "認証パネルの投稿に失敗しました（このチャンネルへの送信権限を確認してください）", true)
		return
	}
	respond(s, i, fmt.Sprintf("認証パネルを置きました。付与ロール: <@&%s>\n※ ボットに「ロールの管理」権限があり、そのロールよりボットのロールが上にないと付与できません", roleID), true)
}

// ---- Grant poller: the Worker stores pending grants, the bot
// applies them. Enabled only when ISSUEEE_VERIFY_API_SECRET is set
// (it must match the Worker's VERIFY_API_SECRET).

type pendingGrant struct {
	Guild string `json:"guild"`
	User  string `json:"user"`
}

var verifyHTTP = &http.Client{Timeout: 15 * time.Second}

func verifyGrantsURL() string { return verifyBaseURL() + "/verify/grants" }
func verifyAckURL() string    { return verifyBaseURL() + "/verify/ack" }

// fetchPendingGrants reads the Worker's pending grant list.
func fetchPendingGrants(secret string) ([]pendingGrant, error) {
	req, err := http.NewRequest(http.MethodGet, verifyGrantsURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Verify-Secret", secret)
	res, err := verifyHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("grants取得: HTTP %d", res.StatusCode)
	}
	var body struct {
		Grants []pendingGrant `json:"grants"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Grants, nil
}

// ackGrant tells the Worker a grant has been applied (or dropped),
// so it leaves the pending list.
func ackGrant(secret string, g pendingGrant) {
	b, _ := json.Marshal(g)
	req, err := http.NewRequest(http.MethodPost, verifyAckURL(), bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("X-Verify-Secret", secret)
	req.Header.Set("Content-Type", "application/json")
	res, err := verifyHTTP.Do(req)
	if err == nil {
		res.Body.Close()
	}
}

// pollVerifyGrants runs forever: every 20 seconds it applies the
// pending web-verification grants. The role for each guild comes
// from the bot's own config (set with /verify), never from the
// Worker. A grant whose guild has no role configured, or whose
// member has left, is acked and dropped; other failures are left
// pending for the next round (the Worker expires them after 1h).
func pollVerifyGrants(s *discordgo.Session) {
	secret := os.Getenv("ISSUEEE_VERIFY_API_SECRET")
	if secret == "" {
		fmt.Println("Web認証ポーリング: 無効（ISSUEEE_VERIFY_API_SECRET未設定）")
		return
	}
	fmt.Println("Web認証ポーリング: 20秒間隔")
	for {
		grants, err := fetchPendingGrants(secret)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Web認証ポーリング失敗: %v\n", err)
		}
		for _, g := range grants {
			st, ok := cfg.get(g.Guild)
			if !ok || st.VerifyRoleID == "" {
				ackGrant(secret, g)
				continue
			}
			err := s.GuildMemberRoleAdd(g.Guild, g.User, st.VerifyRoleID)
			if err == nil {
				fmt.Printf("Web認証: ギルド %s のユーザー %s にロールを付与しました\n", g.Guild, g.User)
				ackGrant(secret, g)
				continue
			}
			if restErr, ok := err.(*discordgo.RESTError); ok && restErr.Response != nil && restErr.Response.StatusCode == 404 {
				ackGrant(secret, g) // not a member anymore; drop
				continue
			}
			fmt.Fprintf(os.Stderr, "Web認証のロール付与に失敗（ギルド %s / ユーザー %s）: %v\n", g.Guild, g.User, err)
		}
		time.Sleep(20 * time.Second)
	}
}

// --- Gateway health heartbeat -------------------------------------------
// The watchdog only used to check that the process was alive, which
// misses a half-dead gateway session (process up, Discord connection
// stale, interactions failing with "Unknown interaction"). healthLoop
// keeps a heartbeat file fresh while gateway heartbeat ACKs are
// recent; the watchdog script restarts the service when it goes stale.

const healthFileDefault = "health.ok"

// gatewayHealthy reports whether the last heartbeat ACK is recent
// enough to consider the gateway connection alive. Discord's
// heartbeat interval is ~41s, so 120s of silence means trouble.
func gatewayHealthy(latency time.Duration) bool {
	return latency >= 0 && latency < 120*time.Second
}

func healthLoop(s *discordgo.Session) {
	path := envOr("ISSUEEE_HEALTH_FILE", healthFileDefault)
	for {
		if gatewayHealthy(s.HeartbeatLatency()) {
			tmp := path + ".tmp"
			body := fmt.Sprintf("%d\n", time.Now().Unix())
			if err := os.WriteFile(tmp, []byte(body), 0o644); err == nil {
				_ = os.Rename(tmp, path)
			}
		}
		time.Sleep(30 * time.Second)
	}
}
