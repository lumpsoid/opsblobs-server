package reqid

import (
	"context"
	"testing"
)

func TestWithContextRoundtrip(t *testing.T) {
	ctx := WithContext(context.Background(), "abc123")
	if got := FromContext(ctx); got != "abc123" {
		t.Fatalf("FromContext = %q, want %q", got, "abc123")
	}
}

func TestFromContextEmptyWhenUnset(t *testing.T) {
	if got := FromContext(context.Background()); got != "" {
		t.Fatalf("FromContext on bare context = %q, want empty", got)
	}
}

func TestNewIsNonEmptyAndVaries(t *testing.T) {
	a, b := New(), New()
	if a == "" || b == "" {
		t.Fatalf("New() returned empty ID: %q, %q", a, b)
	}
	if a == b {
		t.Fatalf("two calls to New() returned the same ID: %q", a)
	}
}
