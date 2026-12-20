package claudecode

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// DefaultMaxConcurrent is how many CLI processes run at once when
// CLAUDE_CLI_MAX_CONCURRENT is not set. Each process needs about 300 MB, so
// two fit a container limited to 1 GB next to the application itself.
const DefaultMaxConcurrent = 2

// MaxConcurrentFromEnv reads CLAUDE_CLI_MAX_CONCURRENT. Unset or empty gives
// DefaultMaxConcurrent; anything but a positive whole number is an error.
func MaxConcurrentFromEnv() (int, error) {
	raw := strings.TrimSpace(os.Getenv("CLAUDE_CLI_MAX_CONCURRENT"))
	if raw == "" {
		return DefaultMaxConcurrent, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid CLAUDE_CLI_MAX_CONCURRENT %q (expected a whole number of at least 1)", raw)
	}
	return n, nil
}

// slots bounds the CLI processes of the whole application: classification,
// OCR and connection tests share it, whichever Provider value they use.
var slots struct {
	once sync.Once
	ch   chan struct{}
}

// initSlots sizes the pool on first use. An invalid setting falls back to the
// default here; the application rejects it at startup before any call.
func initSlots() {
	slots.once.Do(func() {
		n, err := MaxConcurrentFromEnv()
		if err != nil {
			n = DefaultMaxConcurrent
		}
		slots.ch = make(chan struct{}, n)
	})
}

// acquireSlot waits for a free process slot, or for ctx to end. The returned
// function gives the slot back and must be called exactly once.
func acquireSlot(ctx context.Context) (release func(), err error) {
	initSlots()
	ch := slots.ch
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
