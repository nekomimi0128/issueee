package main

import (
	"testing"
	"time"
)

func TestVerifyLink(t *testing.T) {
	t.Setenv("ISSUEEE_VERIFY_BASE_URL", "")
	if got, want := verifyLink("123"), "https://issueee-linked-roles.nekomimi-0128.workers.dev/verify?guild=123"; got != want {
		t.Fatalf("verifyLink default = %q, want %q", got, want)
	}
	t.Setenv("ISSUEEE_VERIFY_BASE_URL", "https://example.com/")
	if got, want := verifyLink("123"), "https://example.com/verify?guild=123"; got != want {
		t.Fatalf("verifyLink override = %q, want %q", got, want)
	}
	p := verifyPanel("123")
	if len(p.Components) != 1 {
		t.Fatalf("panel components = %d, want 1", len(p.Components))
	}
}

func TestGatewayHealthy(t *testing.T) {
	if !gatewayHealthy(500 * time.Millisecond) {
		t.Fatal("fresh ack should be healthy")
	}
	if !gatewayHealthy(119 * time.Second) {
		t.Fatal("119s should still be healthy")
	}
	if gatewayHealthy(120 * time.Second) {
		t.Fatal("120s of silence should be unhealthy")
	}
	if gatewayHealthy(10 * time.Minute) {
		t.Fatal("10min of silence should be unhealthy")
	}
}
