package llmerrors

import (
	"errors"
	"fmt"
	"testing"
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
