package main

// One-time state migration seed: when ISSUEEE_STATE_SEED holds a JSON
// object mapping relative file paths to base64 contents, and the
// marker file does not exist yet, the files are written into the
// working directory (the /data volume on Railway) before any config
// is loaded. The marker prevents re-seeding on later restarts, so
// live state is never overwritten. Remove the env var after use.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const stateSeedMarker = ".state-seeded"

func restoreStateSeed() {
	raw := os.Getenv("ISSUEEE_STATE_SEED")
	if raw == "" {
		return
	}
	if _, err := os.Stat(stateSeedMarker); err == nil {
		return
	}
	var files map[string]string
	if err := json.Unmarshal([]byte(raw), &files); err != nil {
		fmt.Fprintf(os.Stderr, "警告: ISSUEEE_STATE_SEED を読めません: %v\n", err)
		return
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			fmt.Fprintf(os.Stderr, "警告: シードのパスを拒否しました: %s\n", name)
			return
		}
		data, err := base64.StdEncoding.DecodeString(files[name])
		if err != nil {
			fmt.Fprintf(os.Stderr, "警告: シード %s をデコードできません: %v\n", name, err)
			return
		}
		if dir := filepath.Dir(clean); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintf(os.Stderr, "警告: シード用ディレクトリ作成失敗: %v\n", err)
				return
			}
		}
		tmp := clean + ".seed-tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "警告: シード %s の書き込み失敗: %v\n", name, err)
			return
		}
		if err := os.Rename(tmp, clean); err != nil {
			fmt.Fprintf(os.Stderr, "警告: シード %s の配置失敗: %v\n", name, err)
			return
		}
		fmt.Printf("状態シードを復元: %s (%d bytes)\n", clean, len(data))
	}
	if err := os.WriteFile(stateSeedMarker, []byte("seeded\n"), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "警告: シードマーカー書き込み失敗: %v\n", err)
	}
}
