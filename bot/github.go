package main

// GitHub App integration: issues filed in a guild that has a
// repository linked (/ghlink) are forwarded to that repository's
// GitHub Issues as the app (issueee-bot[bot]). The app identity is
// proven with the app's private key: a short-lived JWT signed with
// the key is exchanged for an installation token. Forwarding is
// best-effort — failures are logged and never fail the Discord
// operation that filed or changed the issue.

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const ghAPIBase = "https://api.github.com"

// ghAppInstallURL is where a repository owner installs the app.
const ghAppInstallURL = "https://github.com/apps/issueee-bot/installations/new"

type ghToken struct {
	value   string
	expires time.Time
}

type ghClient struct {
	appID int64
	key   *rsa.PrivateKey
	http  *http.Client

	mu     sync.Mutex
	tokens map[int64]ghToken // by installation ID
	labels map[string]bool   // ensured "owner/repo/label" set
}

func loadGHClient(appID int64, keyPath string) (*ghClient, error) {
	var b []byte
	if content := os.Getenv("ISSUEEE_GH_KEY_CONTENT"); content != "" {
		b = []byte(strings.ReplaceAll(content, "\\n", "\n"))
	} else {
		var err error
		b, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("秘密鍵のPEMをデコードできませんでした")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k8, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		key, ok = k8.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("秘密鍵がRSA鍵ではありません")
		}
	} else {
		return nil, fmt.Errorf("秘密鍵をパースできませんでした")
	}
	return &ghClient{
		appID:  appID,
		key:    key,
		http:   &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
		tokens: make(map[int64]ghToken),
	}, nil
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// jwt mints a GitHub App JWT (valid 9 minutes, issued 1 minute in
// the past to absorb clock skew).
func (c *ghClient) jwt() (string, error) {
	now := time.Now()
	header := b64url([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload := b64url([]byte(fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":%d}`,
		now.Add(-time.Minute).Unix(), now.Add(9*time.Minute).Unix(), c.appID)))
	signing := header + "." + payload
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64url(sig), nil
}

func (c *ghClient) do(method, url, token string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "IssuEEE-bot")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// installationID resolves the app's installation on a repository.
func (c *ghClient) installationID(owner, repo string) (int64, error) {
	jwt, err := c.jwt()
	if err != nil {
		return 0, err
	}
	code, b, err := c.do("GET", fmt.Sprintf("%s/repos/%s/%s/installation", ghAPIBase, owner, repo), jwt, nil)
	if err != nil {
		return 0, err
	}
	if code == 404 {
		return 0, fmt.Errorf("not installed")
	}
	if code != 200 {
		return 0, fmt.Errorf("installation lookup: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

// installed reports whether the app is installed on the repository.
func (c *ghClient) installed(owner, repo string) (bool, error) {
	_, err := c.installationID(owner, repo)
	if err != nil {
		if err.Error() == "not installed" {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (c *ghClient) token(installationID int64) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tokens[installationID]; ok && time.Until(t.expires) > 5*time.Minute {
		return t.value, nil
	}
	jwt, err := c.jwt()
	if err != nil {
		return "", err
	}
	code, b, err := c.do("POST", fmt.Sprintf("%s/app/installations/%d/access_tokens", ghAPIBase, installationID), jwt, nil)
	if err != nil {
		return "", err
	}
	if code != 201 {
		return "", fmt.Errorf("access token: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", err
	}
	c.tokens[installationID] = ghToken{value: out.Token, expires: out.ExpiresAt}
	return out.Token, nil
}

func (c *ghClient) repoToken(owner, repo string) (string, error) {
	id, err := c.installationID(owner, repo)
	if err != nil {
		return "", err
	}
	return c.token(id)
}

// createIssue files a GitHub issue and returns its number. The
// urgency label is attached when it can be ensured; if GitHub
// rejects the labels the issue is retried without them.
func (c *ghClient) createIssue(owner, repo, title, body, urgency string, tags []string) (int, error) {
	tok, err := c.repoToken(owner, repo)
	if err != nil {
		return 0, err
	}
	payload := map[string]any{"title": title, "body": body}
	var labels []string
	if name, color, ok := urgencyLabel(urgency); ok {
		if err := c.ensureLabel(owner, repo, tok, name, color); err == nil {
			labels = append(labels, name)
		} else {
			fmt.Fprintf(os.Stderr, "ラベルの確認に失敗 (%s/%s %s): %v\n", owner, repo, name, err)
		}
	}
	for _, t := range tags {
		name := "タグ:" + t
		if err := c.ensureLabel(owner, repo, tok, name, "d9a834"); err == nil {
			labels = append(labels, name)
		} else {
			fmt.Fprintf(os.Stderr, "ラベルの確認に失敗 (%s/%s %s): %v\n", owner, repo, name, err)
		}
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	post := func() (int, []byte, error) {
		return c.do("POST", fmt.Sprintf("%s/repos/%s/%s/issues", ghAPIBase, owner, repo), tok, payload)
	}
	code, b, err := post()
	if err != nil {
		return 0, err
	}
	if code != 201 && payload["labels"] != nil {
		// Labels can still be rejected (permissions, renames);
		// the issue itself matters more.
		delete(payload, "labels")
		code, b, err = post()
		if err != nil {
			return 0, err
		}
	}
	if code != 201 {
		return 0, fmt.Errorf("create issue: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	var out struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return 0, err
	}
	return out.Number, nil
}

// urgencyLabel maps an urgency word to the GitHub label used for
// it. Unknown words get no label.
func urgencyLabel(urgency string) (name, color string, ok bool) {
	switch urgency {
	case "高":
		return "緊急性:高", "b60205", true
	case "低":
		return "緊急性:低", "fbca04", true
	case "無":
		return "緊急性:無", "bfdbf5", true
	}
	return "", "", false
}

// ensureLabel creates the label on the repository if it is
// missing. Ensured labels are cached per repository.
func (c *ghClient) ensureLabel(owner, repo, tok, name, color string) error {
	key := owner + "/" + repo + "/" + name
	c.mu.Lock()
	if c.labels == nil {
		c.labels = make(map[string]bool)
	}
	done := c.labels[key]
	c.mu.Unlock()
	if done {
		return nil
	}
	esc := strings.ReplaceAll(name, ":", "%3A")
	code, _, err := c.do("GET", fmt.Sprintf("%s/repos/%s/%s/labels/%s", ghAPIBase, owner, repo, esc), tok, nil)
	if err != nil {
		return err
	}
	if code == 404 {
		code, b, err := c.do("POST", fmt.Sprintf("%s/repos/%s/%s/labels", ghAPIBase, owner, repo), tok,
			map[string]string{"name": name, "color": color})
		if err != nil {
			return err
		}
		if code != 201 {
			return fmt.Errorf("create label: HTTP %d: %s", code, strings.TrimSpace(string(b)))
		}
	} else if code != 200 {
		return fmt.Errorf("get label: HTTP %d", code)
	}
	c.mu.Lock()
	c.labels[key] = true
	c.mu.Unlock()
	return nil
}

// ghIssueItem is one issue from the GitHub list API.
type ghIssueItem struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"` // open / closed
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`
}

// listIssues returns the repository's issues (PRs included,
// marked) changed since the given time.
func (c *ghClient) listIssues(owner, repo string, since time.Time) ([]ghIssueItem, error) {
	tok, err := c.repoToken(owner, repo)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&per_page=100&since=%s",
		ghAPIBase, owner, repo, since.UTC().Format(time.RFC3339))
	code, b, err := c.do("GET", url, tok, nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("list issues: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	var out []ghIssueItem
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// maxIssueNumber returns the highest issue/PR number on the
// repository (0 when empty) — the import baseline at link time.
func (c *ghClient) maxIssueNumber(owner, repo string) (int, error) {
	tok, err := c.repoToken(owner, repo)
	if err != nil {
		return 0, err
	}
	url := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&per_page=1&sort=created&direction=desc", ghAPIBase, owner, repo)
	code, b, err := c.do("GET", url, tok, nil)
	if err != nil {
		return 0, err
	}
	if code != 200 {
		return 0, fmt.Errorf("max issue number: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	var out []ghIssueItem
	if err := json.Unmarshal(b, &out); err != nil {
		return 0, err
	}
	if len(out) == 0 {
		return 0, nil
	}
	return out[0].Number, nil
}

// setIssueState closes or reopens a GitHub issue.
func (c *ghClient) setIssueState(owner, repo string, number int, closed bool) error {
	tok, err := c.repoToken(owner, repo)
	if err != nil {
		return err
	}
	state := "open"
	if closed {
		state = "closed"
	}
	code, b, err := c.do("PATCH", fmt.Sprintf("%s/repos/%s/%s/issues/%d", ghAPIBase, owner, repo, number), tok,
		map[string]string{"state": state})
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("set issue state: HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	return nil
}

var repoRefRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// parseRepoRef validates an "owner/repo" reference.
func parseRepoRef(s string) (owner, repo string, ok bool) {
	if !repoRefRe.MatchString(s) {
		return "", "", false
	}
	parts := strings.SplitN(s, "/", 2)
	return parts[0], parts[1], true
}

// ghRepoFor returns the repository linked to a guild, if any.
func ghRepoFor(guildID string) (string, bool) {
	mu.Lock()
	defer mu.Unlock()
	st, ok := cfg.get(guildID)
	if !ok || st.GitHubRepo == "" {
		return "", false
	}
	return st.GitHubRepo, true
}

// ghIssueBody renders the GitHub issue body for a forwarded issue.
func ghIssueBody(e entry) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Discordの IssuEEE から転送された課題です（IssuEEE #%d）。\n\n", e.num)
	fmt.Fprintf(&sb, "- 緊急性: %s\n", e.urgency)
	if e.score != nil {
		fmt.Fprintf(&sb, "- S-Score: %.1f\n", *e.score)
	}
	if len(e.tags) > 0 {
		fmt.Fprintf(&sb, "- タグ: %s\n", strings.Join(e.tags, ", "))
	}
	return sb.String()
}

// forwardCreate forwards a freshly filed issue to the guild's
// linked GitHub repository and writes the GH number back into the
// board. Returns the GitHub issue number (0 when not forwarded).
// Failures are logged and swallowed.
func forwardCreate(guildID, board string, e entry) int {
	if ghApp == nil {
		return 0
	}
	repoRef, ok := ghRepoFor(guildID)
	if !ok {
		return 0
	}
	owner, repo, ok := parseRepoRef(repoRef)
	if !ok {
		return 0
	}
	title := e.text
	if r := []rune(title); len(r) > 200 {
		title = string(r[:200])
	}
	ghNum, err := ghApp.createIssue(owner, repo, title, ghIssueBody(e), e.urgency, e.tags)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GitHub転送に失敗 (#%d → %s): %v\n", e.num, repoRef, err)
		return 0
	}
	if _, err := changeGH(board, e.num, ghNum); err != nil {
		fmt.Fprintf(os.Stderr, "GH番号の書き戻しに失敗 (#%d): %v\n", e.num, err)
	}
	return ghNum
}

// forwardState mirrors an issue's open/closed state to GitHub.
// Failures are logged and swallowed.
func forwardState(guildID, board string, num int, status string) {
	if ghApp == nil {
		return
	}
	repoRef, ok := ghRepoFor(guildID)
	if !ok {
		return
	}
	owner, repo, ok := parseRepoRef(repoRef)
	if !ok {
		return
	}
	e, found, err := getEntry(board, num)
	if err != nil || !found || e.gh <= 0 {
		return
	}
	if err := ghApp.setIssueState(owner, repo, e.gh, status == "closed"); err != nil {
		fmt.Fprintf(os.Stderr, "GitHub状態同期に失敗 (#%d → %s#%d): %v\n", num, repoRef, e.gh, err)
	}
}

// backfillGuild forwards a guild's open issues that have no GH
// number yet (e.g. filed before the repository was linked).
// Returns how many were forwarded.
func backfillGuild(guildID, board string) int {
	if ghApp == nil {
		return 0
	}
	if _, ok := ghRepoFor(guildID); !ok {
		return 0
	}
	mu.Lock()
	entries, err := loadOrEmpty(board)
	mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "バックフィルのボード読み込みに失敗 (%s): %v\n", board, err)
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.isIssue && e.status == "open" && e.gh == 0 {
			if forwardCreate(guildID, board, e) > 0 {
				n++
			}
		}
	}
	return n
}

// ghAppIDFromEnv reads the GitHub App ID (0 when unset/invalid).
func ghAppIDFromEnv() int64 {
	n, _ := strconv.ParseInt(os.Getenv("ISSUEEE_GH_APP_ID"), 10, 64)
	return n
}
