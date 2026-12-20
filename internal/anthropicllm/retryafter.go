package anthropicllm

import (
	"net/http"
	"strconv"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// retryAfter returns the wait the API asked for in the response that carried
// apiErr, or zero when it named none. It reads the same headers, in the same
// order, as the SDK's own retry loop (which this provider turns off):
// Retry-After-Ms in milliseconds, then Retry-After in seconds or as an HTTP
// date.
func retryAfter(apiErr *anthropic.Error) time.Duration {
	if apiErr == nil || apiErr.Response == nil {
		return 0
	}
	header := apiErr.Response.Header
	if value := header.Get("Retry-After-Ms"); value != "" {
		if ms, err := strconv.ParseFloat(value, 64); err == nil {
			return positive(time.Duration(ms * float64(time.Millisecond)))
		}
	}
	if value := header.Get("Retry-After"); value != "" {
		if seconds, err := strconv.ParseFloat(value, 64); err == nil {
			return positive(time.Duration(seconds * float64(time.Second)))
		}
		if at, err := http.ParseTime(value); err == nil {
			return positive(time.Until(at))
		}
	}
	return 0
}

func positive(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}
