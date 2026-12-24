package channel

import (
	"net/http"
	"regexp"
	"time"
)

var cpaTraceFormat = regexp.MustCompile(`^([0-9]{14})-[0-9a-f]{16}-([0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`)

// CPA sends a selection timestamp, a credential fingerprint and a request UUID.
// Only the UUID is needed to join an attempt to CPA's diagnostics.
func upstreamCPARequestID(headers http.Header) string {
	values := headers.Values("X-CPA-Trace-Id")
	if len(values) != 1 || len(values[0]) != 68 {
		return ""
	}
	parts := cpaTraceFormat.FindStringSubmatch(values[0])
	if parts == nil {
		return ""
	}
	if _, err := time.Parse("20060102150405", parts[1]); err != nil {
		return ""
	}
	return parts[2]
}
