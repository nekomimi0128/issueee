package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// setupAPITest points the globals at a temp board for guild "111"
// (watched channel "222") and returns a handler with a write key,
// a read-only key and a guild-restricted key.
func setupAPITest(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	oldCfg, oldBoards, oldSession := cfg, boardsDir, discordSession
	cfg = loadConfig(filepath.Join(dir, "guilds.json"))
	boardsDir = filepath.Join(dir, "boards")
	discordSession = nil
	t.Cleanup(func() { cfg, boardsDir, discordSession = oldCfg, oldBoards, oldSession })
	if _, _, err := setupGuild("111", "222"); err != nil {
		t.Fatal(err)
	}
	return newAPIServer([]apiKey{
		{Name: "writer", Key: writerKey},
		{Name: "reader", Key: readerKey, Scopes: []string{"read"}},
		{Name: "scoped", Key: scopedKey, Guilds: []string{"999"}},
	}).handler()
}

func apiCall(t *testing.T, h http.Handler, method, path, key, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: non-JSON response %q", method, path, rec.Body.String())
	}
	return rec.Code, out
}

// Test keys in the real eee_live_… format (43-char base64url body).
var writerKey = "eee_live_" + strings.Repeat("a", 42) + "A"
var readerKey = "eee_live_" + strings.Repeat("b", 42) + "A"
var scopedKey = "eee_live_" + strings.Repeat("c", 42) + "A"

func TestAPIRequiresAuth(t *testing.T) {
	h := setupAPITest(t)
	if code, _ := apiCall(t, h, "GET", "/api/v1/guilds/111/issues", "", "", nil); code != 401 {
		t.Fatalf("no key: want 401, got %d", code)
	}
	if code, _ := apiCall(t, h, "GET", "/api/v1/guilds/111/issues", "eee_live_"+strings.Repeat("z", 42)+"A", "", nil); code != 401 {
		t.Fatalf("wrong key: want 401, got %d", code)
	}
	if code, body := apiCall(t, h, "GET", "/healthz", "", "", nil); code != 200 || body["ok"] != true {
		t.Fatalf("healthz: %d %v", code, body)
	}
	code, body := apiCall(t, h, "GET", "/api/v1/me", writerKey, "", nil)
	if code != 200 || body["name"] != "writer" {
		t.Fatalf("me: %d %v", code, body)
	}
}

func TestAPICreateListPatchClose(t *testing.T) {
	h := setupAPITest(t)
	code, body := apiCall(t, h, "POST", "/api/v1/guilds/111/issues", writerKey,
		`{"text":"Wi-Fiが繋がらない","urgency":"高","score":7.5,"tags":["バグ","Wi-Fi"]}`, nil)
	if code != 201 {
		t.Fatalf("create: %d %v", code, body)
	}
	issue := body["issue"].(map[string]any)
	if issue["number"].(float64) != 1 || issue["status"] != "open" || issue["score_band"] != "高" {
		t.Fatalf("created issue: %v", issue)
	}

	// Read-only key can list but not write.
	if code, body := apiCall(t, h, "GET", "/api/v1/guilds/111/issues", readerKey, "", nil); code != 200 || body["count"].(float64) != 1 {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, _ := apiCall(t, h, "POST", "/api/v1/guilds/111/issues", readerKey, `{"text":"x"}`, nil); code != 403 {
		t.Fatalf("reader write: want 403, got %d", code)
	}
	// Guild-restricted key cannot touch guild 111.
	if code, _ := apiCall(t, h, "GET", "/api/v1/guilds/111/issues", scopedKey, "", nil); code != 403 {
		t.Fatalf("scoped guild: want 403, got %d", code)
	}
	// Search + tag filter.
	if code, body := apiCall(t, h, "GET", "/api/v1/guilds/111/issues?status=all&q=Wi-Fi&tag=バグ", writerKey, "", nil); code != 200 || body["count"].(float64) != 1 {
		t.Fatalf("search: %d %v", code, body)
	}
	// Duplicate check finds the similar issue.
	if code, body := apiCall(t, h, "POST", "/api/v1/guilds/111/duplicates", readerKey, `{"text":"Wi-Fiが繋がらない問題"}`, nil); code != 200 || len(body["duplicates"].([]any)) == 0 {
		t.Fatalf("duplicates: %d %v", code, body)
	}
	// Patch tags/score, then close via the status endpoint.
	code, body = apiCall(t, h, "PATCH", "/api/v1/guilds/111/issues/1", writerKey,
		`{"add_tags":["要確認"],"score":null}`, nil)
	if code != 200 {
		t.Fatalf("patch: %d %v", code, body)
	}
	issue = body["issue"].(map[string]any)
	if issue["score"] != nil || len(issue["tags"].([]any)) != 3 {
		t.Fatalf("patched issue: %v", issue)
	}
	code, body = apiCall(t, h, "POST", "/api/v1/guilds/111/issues/1/close", writerKey, `{"reason":"直した"}`, nil)
	if code != 200 || body["changed"] != true || body["issue"].(map[string]any)["status"] != "closed" {
		t.Fatalf("close: %d %v", code, body)
	}
	// Closing again is a no-op, not an error.
	code, body = apiCall(t, h, "POST", "/api/v1/guilds/111/issues/1/close", writerKey, "", nil)
	if code != 200 || body["changed"] != false {
		t.Fatalf("re-close: %d %v", code, body)
	}
	if code, _ := apiCall(t, h, "GET", "/api/v1/guilds/111/issues/99", writerKey, "", nil); code != 404 {
		t.Fatalf("missing issue: want 404, got %d", code)
	}
	if code, _ := apiCall(t, h, "GET", "/api/v1/guilds/555/issues", writerKey, "", nil); code != 404 {
		t.Fatalf("unsetup guild: want 404, got %d", code)
	}
}

func TestAPIValidationAndIdempotency(t *testing.T) {
	h := setupAPITest(t)
	for _, bad := range []string{
		`{}`, `{"text":"  "}`, `{"text":"x","urgency":"最高"}`,
		`{"text":"x","score":99}`, `not json`,
	} {
		if code, _ := apiCall(t, h, "POST", "/api/v1/guilds/111/issues", writerKey, bad, nil); code != 400 {
			t.Fatalf("bad body %s: want 400, got %d", bad, code)
		}
	}
	hdr := map[string]string{"Idempotency-Key": "abc-123"}
	code, body := apiCall(t, h, "POST", "/api/v1/guilds/111/issues", writerKey, `{"text":"一回だけ"}`, hdr)
	if code != 201 || body["created"] != true {
		t.Fatalf("first: %d %v", code, body)
	}
	code, body = apiCall(t, h, "POST", "/api/v1/guilds/111/issues", writerKey, `{"text":"一回だけ"}`, hdr)
	if code != 200 || body["created"] != false || body["issue"].(map[string]any)["number"].(float64) != 1 {
		t.Fatalf("replay: %d %v", code, body)
	}
	if code, body := apiCall(t, h, "GET", "/api/v1/guilds/111/issues?status=all", writerKey, "", nil); code != 200 || body["count"].(float64) != 1 {
		t.Fatalf("after replay count: %d %v", code, body)
	}
}

func TestParseAPIKeys(t *testing.T) {
	legacy := strings.Repeat("0123456789abcdef", 4) // 旧形式(hex64)は無効
	t.Setenv("ISSUEEE_API_KEYS_JSON", "")
	t.Setenv("ISSUEEE_API_KEYS", "muse-ai:"+writerKey+",viewer:"+readerKey+":read,short:abc,legacy:"+legacy+",bad:"+scopedKey+":admin")
	keys := parseAPIKeys()
	if len(keys) != 2 || keys[0].Name != "muse-ai" || !keys[0].canWrite() || keys[1].canWrite() || !keys[1].canRead() {
		t.Fatalf("keys: %+v", keys)
	}
	t.Setenv("ISSUEEE_API_KEYS_JSON",
		`[{"name":"bot","key":"`+writerKey+`","scopes":["read"],"guilds":["111"]},`+
			`{"name":"legacy","key":"`+legacy+`","scopes":["read","write"]}]`)
	keys = parseAPIKeys()
	if len(keys) != 1 || keys[0].Name != "bot" || !keys[0].allowsGuild("111") || keys[0].allowsGuild("222") {
		t.Fatalf("json keys: %+v", keys)
	}
}

func TestAPIKeyFormat(t *testing.T) {
	for i := 0; i < 20; i++ {
		key, err := generateAPIKey()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(key, "eee_live_") || len(key) != 52 || !validAPIKeyFormat(key) {
			t.Fatalf("generated key has wrong shape: len=%d", len(key))
		}
	}
	k1, _ := generateAPIKey()
	k2, _ := generateAPIKey()
	if k1 == k2 {
		t.Fatal("generated keys must differ")
	}
	for _, bad := range []string{
		"",
		strings.Repeat("0123456789abcdef", 4), // 旧形式
		"eee_test_" + strings.Repeat("a", 42) + "A",  // 接頭辞違い
		"eee_live_" + strings.Repeat("a", 42),        // 短い
		"eee_live_" + strings.Repeat("a", 44),        // 長い
		"eee_live_" + strings.Repeat("a", 41) + "+A", // base64url外の文字
		"eee_live_" + strings.Repeat("a", 43),        // 非正規な末尾
		"EEE_LIVE_" + strings.Repeat("a", 42) + "A",  // 大文字接頭辞
	} {
		if validAPIKeyFormat(bad) {
			t.Fatalf("must reject %q", bad)
		}
	}
	// 旧形式キーは認証でも弾かれる。
	h := setupAPITest(t)
	legacy := strings.Repeat("0123456789abcdef", 4)
	if code, _ := apiCall(t, h, "GET", "/api/v1/me", legacy, "", nil); code != 401 {
		t.Fatalf("legacy key: want 401, got %d", code)
	}
	code, body := apiCall(t, h, "GET", "/api/v1/me", writerKey, "", nil)
	if code != 200 || body["key_prefix"] != "eee_live_" {
		t.Fatalf("me key_prefix: %d %v", code, body)
	}
}
