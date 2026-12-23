package main

// Bot連携用 HTTP API。
//
// Discord上の !issueee 連携コマンドは Muse AI 専用の特権経路として残し、
// 他のボット・外部プログラムからはこのAPIで同じボードを操作できる。
// 認証は Bearer キー必須。キーが未設定ならAPIは起動しない
// (うっかり無認証で公開される事故を防ぐ)。
//
// キーの形式: eee_live_ + 43文字(base64url、256bitランダム)。
// Googleの AIza… のように決まった接頭辞から始まるので、漏れたときに
// IssuEEEのキーだと分かり、シークレットスキャンでも拾いやすい。
// 形式に合わないキーは設定に書いても無効になる(旧形式のキーは要ローテーション)。
// 生成は `issueee-bot genkey`。
//
// キーの設定(どちらか):
//   ISSUEEE_API_KEYS      "名前:キー[:read|:write],名前2:キー2..." 形式。
//                         スコープ省略時は write(readも含む)。
//   ISSUEEE_API_KEYS_JSON [{"name":"...","key":"eee_live_...","scopes":["read","write"],
//                           "guilds":["<guild_id>", ...]}]
//                         guilds を書くとそのキーはそのギルドだけ操作できる。
//
// 待受: ISSUEEE_API_ADDR(例 ":8383")、無ければ :$PORT、
// それも無ければ :8383。Railwayでは $PORT が入るので、
// 同プロジェクトの他サービスからは private networking で届く。
// 外部公開する場合は Railway の公開ドメインを付け、必ずHTTPS経由で使うこと。

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// discordSession is the live Discord session, set by main before the
// API starts. API writes mirror their effects into Discord (channel
// notice, thread, reaction, forum tags) through it. Nil in tests.
var discordSession *discordgo.Session

// APIキーの形式。接頭辞 eee_live_ の後ろに256bitランダムを
// base64url(パディングなし)で付けた43文字が続く。全体で52文字。
// 検出用正規表現: eee_live_[A-Za-z0-9_-]{43}
const (
	apiKeyPrefix    = "eee_live_"
	apiKeyRandomLen = 43 // base64url(32バイト、パディングなし)
)

// validAPIKeyFormat reports whether key has the eee_live_… shape,
// including that the random part is canonical base64url for 32 bytes.
func validAPIKeyFormat(key string) bool {
	if !strings.HasPrefix(key, apiKeyPrefix) {
		return false
	}
	rest := key[len(apiKeyPrefix):]
	if len(rest) != apiKeyRandomLen {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(rest)
	return err == nil && len(raw) == 32
}

// generateAPIKey mints a new key in the eee_live_… format.
func generateAPIKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return apiKeyPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

type apiKey struct {
	Name   string   `json:"name"`
	Key    string   `json:"key"`
	Scopes []string `json:"scopes"`
	Guilds []string `json:"guilds"`
}

func (k apiKey) canRead() bool {
	for _, s := range k.Scopes {
		if s == "read" || s == "write" {
			return true
		}
	}
	return len(k.Scopes) == 0
}

func (k apiKey) canWrite() bool {
	for _, s := range k.Scopes {
		if s == "write" {
			return true
		}
	}
	return len(k.Scopes) == 0
}

func (k apiKey) allowsGuild(guildID string) bool {
	if len(k.Guilds) == 0 {
		return true
	}
	for _, g := range k.Guilds {
		if g == guildID {
			return true
		}
	}
	return false
}

// parseAPIKeys reads the key configuration from the environment.
// Invalid entries are skipped with a warning that never prints the key.
func parseAPIKeys() []apiKey {
	if raw := strings.TrimSpace(os.Getenv("ISSUEEE_API_KEYS_JSON")); raw != "" {
		var keys []apiKey
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			fmt.Fprintln(os.Stderr, "警告: ISSUEEE_API_KEYS_JSON を読めませんでした（APIは無効）")
			return nil
		}
		var out []apiKey
		for _, k := range keys {
			if k.Name == "" || !validAPIKeyFormat(k.Key) {
				fmt.Fprintf(os.Stderr, "警告: APIキー %q は名前が無いか形式が違うため無効です（%s+43文字。issueee-bot genkey で生成）\n", k.Name, apiKeyPrefix)
				continue
			}
			out = append(out, k)
		}
		return out
	}
	var out []apiKey
	for _, part := range strings.Split(os.Getenv("ISSUEEE_API_KEYS"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ":")
		if len(fields) < 2 || len(fields) > 3 || fields[0] == "" || !validAPIKeyFormat(fields[1]) {
			fmt.Fprintf(os.Stderr, "警告: ISSUEEE_API_KEYS の形式が不正な項目を無効にしました（名前:キー[:read|:write]、キーは%s+43文字）\n", apiKeyPrefix)
			continue
		}
		k := apiKey{Name: fields[0], Key: fields[1]}
		if len(fields) == 3 {
			if fields[2] != "read" && fields[2] != "write" {
				fmt.Fprintf(os.Stderr, "警告: APIキー %q のスコープ %q は不正なため無効です\n", k.Name, fields[2])
				continue
			}
			k.Scopes = []string{fields[2]}
		}
		out = append(out, k)
	}
	return out
}

func apiAddr() string {
	if v := strings.TrimSpace(os.Getenv("ISSUEEE_API_ADDR")); v != "" {
		return v
	}
	if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		return ":" + p
	}
	return ":8383"
}

type apiServer struct {
	keys []apiKey

	mu       sync.Mutex
	hits     map[string][]time.Time // key name -> request times (rate limit)
	idem     map[string]idemRecord  // key name + Idempotency-Key -> created issue
	idemSeen map[string]time.Time
}

type idemRecord struct {
	guildID string
	num     int
}

func newAPIServer(keys []apiKey) *apiServer {
	return &apiServer{
		keys:     keys,
		hits:     map[string][]time.Time{},
		idem:     map[string]idemRecord{},
		idemSeen: map[string]time.Time{},
	}
}

// startAPIServer starts the Bot API when keys are configured.
// Without keys it logs that the API is disabled and returns.
func startAPIServer() {
	keys := parseAPIKeys()
	if len(keys) == 0 {
		fmt.Println("Bot API: 無効（ISSUEEE_API_KEYS / ISSUEEE_API_KEYS_JSON 未設定）")
		return
	}
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		names = append(names, k.Name)
	}
	srv := &http.Server{
		Addr:              apiAddr(),
		Handler:           newAPIServer(keys).handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("Bot API: %s で待受（連携キー: %s）\n", srv.Addr, strings.Join(names, ", "))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Bot API の待受に失敗: %v\n", err)
	}
}

func (a *apiServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "issueee"})
	})
	mux.HandleFunc("GET /api/v1/me", a.auth(false, a.handleMe))
	mux.HandleFunc("GET /api/v1/guilds/{guild}/issues", a.auth(false, a.handleList))
	mux.HandleFunc("POST /api/v1/guilds/{guild}/issues", a.auth(true, a.handleCreate))
	mux.HandleFunc("POST /api/v1/guilds/{guild}/duplicates", a.auth(false, a.handleDuplicates))
	mux.HandleFunc("GET /api/v1/guilds/{guild}/issues/{num}", a.auth(false, a.handleGet))
	mux.HandleFunc("PATCH /api/v1/guilds/{guild}/issues/{num}", a.auth(true, a.handlePatch))
	mux.HandleFunc("POST /api/v1/guilds/{guild}/issues/{num}/close", a.auth(true, a.handleStatus("closed")))
	mux.HandleFunc("POST /api/v1/guilds/{guild}/issues/{num}/open", a.auth(true, a.handleStatus("open")))
	return mux
}

type apiHandler func(w http.ResponseWriter, r *http.Request, key apiKey)

// auth checks the Bearer key (constant-time), scope and rate limit.
func (a *apiServer) auth(write bool, next apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		var matched *apiKey
		if !validAPIKeyFormat(token) {
			// 形式違い（旧形式キー含む）は照合前に弾く。形式は公開情報。
			token = ""
		}
		for i := range a.keys {
			if subtle.ConstantTimeCompare([]byte(token), []byte(a.keys[i].Key)) == 1 {
				matched = &a.keys[i]
			}
		}
		if matched == nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "有効なAPIキーがありません")
			return
		}
		if write && !matched.canWrite() {
			writeAPIError(w, http.StatusForbidden, "forbidden", "このキーには書き込み権限がありません")
			return
		}
		if !write && !matched.canRead() {
			writeAPIError(w, http.StatusForbidden, "forbidden", "このキーには読み取り権限がありません")
			return
		}
		if guild := r.PathValue("guild"); guild != "" && !matched.allowsGuild(guild) {
			writeAPIError(w, http.StatusForbidden, "forbidden", "このキーはそのギルドを操作できません")
			return
		}
		if !a.allow(matched.Name) {
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "リクエストが多すぎます（120回/分まで）")
			return
		}
		next(w, r, *matched)
	}
}

// allow is a simple per-key sliding-window rate limit: 120/minute.
func (a *apiServer) allow(name string) bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	kept := a.hits[name][:0]
	for _, t := range a.hits[name] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 120 {
		a.hits[name] = kept
		return false
	}
	a.hits[name] = append(kept, now)
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"code": code, "message": message},
	})
}

// decodeJSON reads a size-capped JSON body. An empty body is allowed
// when optional is set (close/open with no reason, for example).
func decodeJSON(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "本文を読めませんでした")
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		if optional {
			return true
		}
		writeAPIError(w, http.StatusBadRequest, "bad_request", "JSON本文が必要です")
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "JSONの形式が不正です")
		return false
	}
	return true
}

// issueJSON is the API representation of one issue.
func issueJSON(guildID string, e entry) map[string]any {
	var score any
	bandName := ""
	if e.score != nil {
		score = *e.score
		bandName = band(*e.score)
	}
	tags := e.tags
	if tags == nil {
		tags = []string{}
	}
	var gh any
	if e.gh > 0 {
		gh = e.gh
	}
	return map[string]any{
		"guild_id":     guildID,
		"number":       e.num,
		"status":       e.status,
		"urgency":      e.urgency,
		"score":        score,
		"score_band":   bandName,
		"github_issue": gh,
		"tags":         tags,
		"text":         e.text,
	}
}

func duplicatesJSON(dups []similarIssue) []map[string]any {
	out := []map[string]any{}
	for _, d := range dups {
		out = append(out, map[string]any{
			"number":     d.entry.num,
			"status":     d.entry.status,
			"text":       d.entry.text,
			"similarity": float64(int(d.score*1000+0.5)) / 1000,
		})
	}
	return out
}

// resolveAPIBoard resolves a guild to its board, or writes a 404.
func resolveAPIBoard(w http.ResponseWriter, guildID string) (guildSettings, bool) {
	st, ok := resolveGuild(guildID)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "guild_not_setup",
			"そのギルドはまだ /setup されていません")
		return guildSettings{}, false
	}
	return st, true
}

func (a *apiServer) handleMe(w http.ResponseWriter, r *http.Request, key apiKey) {
	scopes := key.Scopes
	if len(scopes) == 0 {
		scopes = []string{"read", "write"}
	}
	guilds := key.Guilds
	if guilds == nil {
		guilds = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": key.Name, "scopes": scopes, "guilds": guilds,
		"all_guilds": len(key.Guilds) == 0,
		"key_prefix": apiKeyPrefix,
	})
}

func (a *apiServer) handleList(w http.ResponseWriter, r *http.Request, key apiKey) {
	guildID := r.PathValue("guild")
	st, ok := resolveAPIBoard(w, guildID)
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	if status != "open" && status != "closed" && status != "all" {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "status は open / closed / all のいずれかです")
		return
	}
	found, err := searchBoard(st.BoardPath, r.URL.Query().Get("q"), r.URL.Query().Get("tag"))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "ボードを読めませんでした")
		return
	}
	issues := []map[string]any{}
	for _, e := range found {
		if status != "all" && e.status != status {
			continue
		}
		issues = append(issues, issueJSON(guildID, e))
	}
	sort.Slice(issues, func(i, j int) bool {
		return issues[i]["number"].(int) < issues[j]["number"].(int)
	})
	writeJSON(w, http.StatusOK, map[string]any{"issues": issues, "count": len(issues)})
}

type createRequest struct {
	Text    string   `json:"text"`
	Urgency string   `json:"urgency"`
	Score   *float64 `json:"score"`
	Tags    []string `json:"tags"`
	Notify  *bool    `json:"notify"` // Discord監視チャンネルへ知らせるか(既定 true)
}

func validUrgency(u string) bool { return u == "無" || u == "低" || u == "高" }

func (a *apiServer) handleCreate(w http.ResponseWriter, r *http.Request, key apiKey) {
	guildID := r.PathValue("guild")
	st, ok := resolveAPIBoard(w, guildID)
	if !ok {
		return
	}
	var req createRequest
	if !decodeJSON(w, r, &req, false) {
		return
	}
	text := flatten(req.Text)
	if text == "" {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "text が必要です")
		return
	}
	if runes := []rune(text); len(runes) > 1000 {
		text = string(runes[:1000]) + "…"
	}
	urgency := req.Urgency
	if urgency == "" {
		urgency = "低"
	}
	if !validUrgency(urgency) {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "urgency は 無 / 低 / 高 のいずれかです")
		return
	}
	if req.Score != nil && (*req.Score < 0 || *req.Score > 10) {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "score は 0.0〜10.0 です")
		return
	}
	tags := parseTags(strings.Join(req.Tags, ","))

	// Idempotency-Key: 同じキーの再送は二重起票せず、最初の課題を返す。
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey != "" {
		a.mu.Lock()
		rec, seen := a.idem[key.Name+"\x00"+idemKey]
		a.mu.Unlock()
		if seen && rec.guildID == guildID {
			if e, found, err := getEntry(st.BoardPath, rec.num); err == nil && found {
				writeJSON(w, http.StatusOK, map[string]any{
					"issue": issueJSON(guildID, e), "created": false,
					"duplicates": []map[string]any{},
				})
				return
			}
		}
	}

	num, dups, err := fileIssue(st.BoardPath, text, urgency, req.Score, tags)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "起票に失敗しました")
		return
	}
	if idemKey != "" {
		a.mu.Lock()
		// 古い記録を掃除する(24時間)。
		for k, t := range a.idemSeen {
			if time.Since(t) > 24*time.Hour {
				delete(a.idem, k)
				delete(a.idemSeen, k)
			}
		}
		a.idem[key.Name+"\x00"+idemKey] = idemRecord{guildID: guildID, num: num}
		a.idemSeen[key.Name+"\x00"+idemKey] = time.Now()
		a.mu.Unlock()
	}

	// Discord側にも通常起票と同じ姿で出す(監視チャンネル通知+議論スレッド)。
	notify := req.Notify == nil || *req.Notify
	if notify && discordSession != nil && st.ChannelID != "" {
		msg := fmt.Sprintf("API経由で起票を受け付けました（#%d、連携元: %s）。\n", num, key.Name) + dataBlock(
			[2]string{"event", "issue.filed"},
			[2]string{"from", key.Name},
			[2]string{"to", "IssuEEE"},
			[2]string{"issue", fmt.Sprintf("#%d", num)},
			[2]string{"status", "open"},
			[2]string{"via", "api"},
		) + "\n" + flatten(text)
		if sent, err := discordSession.ChannelMessageSend(st.ChannelID, msg); err == nil {
			recordMessage(st.BoardPath, num, st.ChannelID, sent.ID)
			startIssueThread(discordSession, st.BoardPath, st.ChannelID, sent.ID, num, text)
		} else {
			fmt.Fprintf(os.Stderr, "API起票のDiscord通知に失敗 (#%d): %v\n", num, err)
		}
	}
	forwardCreate(guildID, st.BoardPath, entry{
		isIssue: true, num: num, urgency: urgency, score: req.Score, tags: tags, text: text,
	})
	if discordSession != nil {
		refreshPresence(discordSession)
	}
	fmt.Printf("Bot API: %s が guild %s に #%d を起票しました\n", key.Name, guildID, num)

	e, found, err := getEntry(st.BoardPath, num)
	if err != nil || !found {
		e = entry{isIssue: true, num: num, status: "open", urgency: urgency, score: req.Score, tags: tags, text: text}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"issue": issueJSON(guildID, e), "created": true,
		"duplicates": duplicatesJSON(dups),
	})
}

func (a *apiServer) handleDuplicates(w http.ResponseWriter, r *http.Request, key apiKey) {
	guildID := r.PathValue("guild")
	st, ok := resolveAPIBoard(w, guildID)
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if !decodeJSON(w, r, &req, false) {
		return
	}
	text := flatten(req.Text)
	if text == "" {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "text が必要です")
		return
	}
	mu.Lock()
	entries, err := loadOrEmpty(st.BoardPath)
	mu.Unlock()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "ボードを読めませんでした")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"duplicates": duplicatesJSON(findSimilar(entries, text)),
	})
}

func apiIssueNum(w http.ResponseWriter, r *http.Request) (int, bool) {
	num, err := strconv.Atoi(r.PathValue("num"))
	if err != nil || num <= 0 {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "課題番号が不正です")
		return 0, false
	}
	return num, true
}

func (a *apiServer) handleGet(w http.ResponseWriter, r *http.Request, key apiKey) {
	guildID := r.PathValue("guild")
	st, ok := resolveAPIBoard(w, guildID)
	if !ok {
		return
	}
	num, ok := apiIssueNum(w, r)
	if !ok {
		return
	}
	e, found, err := getEntry(st.BoardPath, num)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "ボードを読めませんでした")
		return
	}
	if !found {
		writeAPIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("#%d は見つかりませんでした", num))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"issue": issueJSON(guildID, e)})
}

// applyStatusChange changes an issue's status and mirrors the change
// into Discord/GitHub exactly like the slash-command path. It reports
// whether anything actually changed.
func applyStatusChange(guildID string, st guildSettings, num int, status, reason, actor string) (bool, error) {
	e, found, err := getEntry(st.BoardPath, num)
	if err != nil || !found {
		return false, err
	}
	if e.status == status {
		return false, nil
	}
	changed, err := changeStatus(st.BoardPath, num, status)
	if err != nil || !changed {
		return false, err
	}
	if discordSession != nil {
		updateReaction(discordSession, st.BoardPath, num, status)
		syncForumTags(discordSession, st.BoardPath, num, status, reason)
		announceThreadStatus(discordSession, st.BoardPath, num, status)
		updateThreadState(discordSession, st.BoardPath, num, status)
		refreshPresence(discordSession)
	}
	forwardState(guildID, st.BoardPath, num, status)
	fmt.Printf("Bot API: %s が guild %s の #%d を %s にしました\n", actor, guildID, num, status)
	return true, nil
}

func (a *apiServer) handleStatus(status string) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, key apiKey) {
		guildID := r.PathValue("guild")
		st, ok := resolveAPIBoard(w, guildID)
		if !ok {
			return
		}
		num, ok := apiIssueNum(w, r)
		if !ok {
			return
		}
		var req struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &req, true) {
			return
		}
		if _, found, err := getEntry(st.BoardPath, num); err != nil || !found {
			writeAPIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("#%d は見つかりませんでした", num))
			return
		}
		changed, err := applyStatusChange(guildID, st, num, status, flatten(req.Reason), key.Name)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal", "状態変更に失敗しました")
			return
		}
		e, _, _ := getEntry(st.BoardPath, num)
		writeJSON(w, http.StatusOK, map[string]any{
			"issue": issueJSON(guildID, e), "changed": changed,
		})
	}
}

func (a *apiServer) handlePatch(w http.ResponseWriter, r *http.Request, key apiKey) {
	guildID := r.PathValue("guild")
	st, ok := resolveAPIBoard(w, guildID)
	if !ok {
		return
	}
	num, ok := apiIssueNum(w, r)
	if !ok {
		return
	}
	var fields map[string]json.RawMessage
	if !decodeJSON(w, r, &fields, false) {
		return
	}
	e, found, err := getEntry(st.BoardPath, num)
	if err != nil || !found {
		writeAPIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("#%d は見つかりませんでした", num))
		return
	}
	// まず全部検証してから適用する(半端に変わらないように)。
	var (
		newStatus  *string
		newUrgency *string
		scoreSet   bool
		newScore   *float64
		newTags    *[]string
		addTags    []string
		reason     string
	)
	for name, raw := range fields {
		switch name {
		case "status":
			var v string
			if json.Unmarshal(raw, &v) != nil || (v != "open" && v != "closed") {
				writeAPIError(w, http.StatusBadRequest, "bad_request", "status は open / closed のいずれかです")
				return
			}
			newStatus = &v
		case "urgency":
			var v string
			if json.Unmarshal(raw, &v) != nil || !validUrgency(v) {
				writeAPIError(w, http.StatusBadRequest, "bad_request", "urgency は 無 / 低 / 高 のいずれかです")
				return
			}
			newUrgency = &v
		case "score":
			scoreSet = true
			if string(raw) != "null" {
				var v float64
				if json.Unmarshal(raw, &v) != nil || v < 0 || v > 10 {
					writeAPIError(w, http.StatusBadRequest, "bad_request", "score は 0.0〜10.0、解除は null です")
					return
				}
				newScore = &v
			}
		case "tags":
			var v []string
			if json.Unmarshal(raw, &v) != nil {
				writeAPIError(w, http.StatusBadRequest, "bad_request", "tags は文字列の配列です")
				return
			}
			parsed := parseTags(strings.Join(v, ","))
			newTags = &parsed
		case "add_tags":
			var v []string
			if json.Unmarshal(raw, &v) != nil {
				writeAPIError(w, http.StatusBadRequest, "bad_request", "add_tags は文字列の配列です")
				return
			}
			addTags = parseTags(strings.Join(v, ","))
		case "reason":
			_ = json.Unmarshal(raw, &reason)
		default:
			writeAPIError(w, http.StatusBadRequest, "bad_request",
				"変更できるのは status / urgency / score / tags / add_tags / reason です")
			return
		}
	}
	if newUrgency != nil {
		if _, err := changeUrgency(st.BoardPath, num, *newUrgency); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal", "緊急性の変更に失敗しました")
			return
		}
	}
	if scoreSet {
		if _, err := changeScore(st.BoardPath, num, newScore); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal", "スコアの変更に失敗しました")
			return
		}
	}
	if newTags != nil || len(addTags) > 0 {
		tags := e.tags
		if newTags != nil {
			tags = *newTags
		}
		tags = mergeTags(tags, addTags)
		if _, err := changeTags(st.BoardPath, num, tags); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal", "タグの変更に失敗しました")
			return
		}
	}
	changed := false
	if newStatus != nil {
		c, err := applyStatusChange(guildID, st, num, *newStatus, flatten(reason), key.Name)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal", "状態変更に失敗しました")
			return
		}
		changed = c
	}
	e, _, _ = getEntry(st.BoardPath, num)
	writeJSON(w, http.StatusOK, map[string]any{
		"issue": issueJSON(guildID, e), "changed": changed,
	})
}
