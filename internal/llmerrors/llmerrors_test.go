package llmerrors

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestIsDocumentIndependent(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("page 3: %w", ErrAccount), true},
		{fmt.Errorf("page 3: %w", ErrTransient), true},
		{fmt.Errorf("page 3: %w", ErrTruncated), false},
		{fmt.Errorf("page 3: %w", ErrRefused), false},
		{errors.New("something else"), false},
		{nil, false},
	}
	for _, c := range cases {
		if got := IsDocumentIndependent(c.err); got != c.want {
			t.Errorf("IsDocumentIndependent(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	base := fmt.Errorf("%w: 429 from the provider", ErrTransient)

	if _, ok := RetryAfter(base); ok {
		t.Fatal("an error without a retry-after must report none")
	}
	if got := WithRetryAfter(base, 0); got != base {
		t.Fatal("a zero delay must leave the error unchanged")
	}
	if WithRetryAfter(nil, time.Second) != nil {
		t.Fatal("a nil error stays nil")
	}

	wrapped := fmt.Errorf("outer: %w", WithRetryAfter(base, 7*time.Second))
	delay, ok := RetryAfter(wrapped)
	if !ok || delay != 7*time.Second {
		t.Fatalf("RetryAfter = %v, %v; want 7s, true", delay, ok)
	}
	if !errors.Is(wrapped, ErrTransient) {
		t.Fatal("the error class must survive the annotation")
	}
	if wrapped.Error() != "outer: "+base.Error() {
		t.Fatalf("message changed: %q", wrapped.Error())
	}
}
