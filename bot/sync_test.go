package main

import (
	"strings"
	"testing"
)

// parseNumberList accepts comma lists and rejects junk tokens.
func TestParseNumberList(t *testing.T) {
	nums, bad := parseNumberList("1,2,3")
	if bad != "" || len(nums) != 3 || nums[0] != 1 || nums[2] != 3 {
		t.Fatalf("1,2,3 -> %v bad=%q", nums, bad)
	}
	nums, bad = parseNumberList("4、 5　6,5")
	if bad != "" || len(nums) != 3 {
		t.Fatalf("mixed separators/dupes -> %v bad=%q", nums, bad)
	}
	if _, bad = parseNumberList("1,x,3"); bad != "x" {
		t.Fatalf("bad token = %q, want x", bad)
	}
	if _, bad = parseNumberList("0"); bad != "0" {
		t.Fatalf("zero must be rejected, bad=%q", bad)
	}
	nums, bad = parseNumberList("")
	if bad != "" || len(nums) != 0 {
		t.Fatalf("empty -> %v bad=%q", nums, bad)
	}
}

// The digest sorts by score (highest first, unscored last) and
// renders the count header.
func TestFormatDigest(t *testing.T) {
	s1, s2 := 3.0, 9.0
	issues := []entry{
		{isIssue: true, num: 1, status: "open", urgency: "低", score: &s1, text: "a"},
		{isIssue: true, num: 2, status: "open", urgency: "高", score: &s2, text: "b"},
		{isIssue: true, num: 3, status: "open", urgency: "低", text: "c"},
	}
	chunks := formatDigest(issues)
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d", len(chunks))
	}
	lines := strings.Split(chunks[0], "\n")
	if !strings.Contains(lines[0], "3 件") {
		t.Fatalf("header: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "#2 ") || !strings.HasPrefix(lines[3], "#3 ") {
		t.Fatalf("order wrong: %q", chunks[0])
	}
	if got := formatDigest(nil); got != nil {
		t.Fatalf("empty digest = %v, want nil", got)
	}
}

// Thread names are capped so Discord accepts them.
func TestThreadName(t *testing.T) {
	long := threadName(12, strings.Repeat("あ", 200))
	if n := len([]rune(long)); n > 90 {
		t.Fatalf("thread name too long: %d runes", n)
	}
	if got := threadName(3, "abc"); got != "#3 abc" {
		t.Fatalf("thread name = %q", got)
	}
}
