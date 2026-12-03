package providers

import "testing"

func TestRetryAfterFromMessage(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want int
		ok   bool
	}{
		{"json_no_space", `upstream http 429: {"error":{"message":"slow down","retry_after":30}}`, 30, true},
		{"json_space_after_colon", `upstream http 429: {"retry_after": 45}`, 45, true},
		{"quoted_value", `upstream http 429: {"retry_after":"77"}`, 77, true},
		{"escaped_in_string", `upstream http 429: retry_after\":77892 tail`, 77892, true},
		{"fractional", `upstream http 429: {"retry_after": 30.5}`, 31, true},
		{"header_seconds", `upstream http 429: retry-after: 120`, 120, true},
		{"header_ms", `upstream http 429: retry-after-ms: 1500`, 2, true},
		{"underscore_ms", `upstream http 429: retry_after_ms: 250`, 1, true},
		{"missing", `upstream http 429: rate limit hit`, 0, false},
		{"key_without_number", `retry_after: soon`, 0, false},
		{"empty", ``, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := RetryAfterFromMessage(c.msg)
			if ok != c.ok || got != c.want {
				t.Fatalf("want (%d,%v), got (%d,%v)", c.want, c.ok, got, ok)
			}
		})
	}
}