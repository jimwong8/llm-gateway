package providers

import (
	"math"
	"strconv"
	"strings"
)

// RetryAfterFromMessage extracts a recovery hint from an upstream error body
// that was flattened into an error string.
//
// Errors reach the streaming path as text ("upstream http 429: {...}"), so the
// structured RetryAfter() on upstreamHTTPError is not always available. The
// previous parser scanned for the literal `retry_after":` and then collected
// digits, which missed `"retry_after": 30` (space after the colon), quoted
// values, and millisecond hints entirely.
//
// Supported shapes seen in the wild:
//
//	{"retry_after":30} / {"retry_after":30.5} / {"retry_after":"45"}
//	retry_after\":77892            (JSON escaped inside a string)
//	retry-after-ms: 1500
//	retry-after: 120
func RetryAfterFromMessage(msg string) (int, bool) {
	lower := strings.ToLower(msg)
	for _, token := range []string{"retry-after-ms", "retry_after_ms", "retry_after", "retry-after"} {
		idx := 0
		for {
			pos := strings.Index(lower[idx:], token)
			if pos < 0 {
				break
			}
			start := idx + pos + len(token)
			idx = start
			value, ok := numberAfter(lower, start)
			if !ok {
				continue
			}
			if strings.HasSuffix(token, "-ms") || strings.HasSuffix(token, "_ms") {
				secs := int(math.Ceil(value / 1000.0))
				if secs > 0 {
					return secs, true
				}
				continue
			}
			secs := int(math.Ceil(value))
			if secs > 0 {
				return secs, true
			}
		}
	}
	return 0, false
}

// numberAfter reads the first number that follows a key, skipping separators
// (quotes, colon, equals, whitespace) but stopping at anything else so a key in
// prose does not swallow an unrelated number far away.
func numberAfter(s string, from int) (float64, bool) {
	i := from
	for i < len(s) && isHintSeparator(s[i]) {
		i++
	}
	start := i
	seenDigit := false
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
			i++
			continue
		}
		if c == '.' && seenDigit {
			i++
			continue
		}
		break
	}
	if !seenDigit {
		return 0, false
	}
	v, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isHintSeparator(c byte) bool {
	switch c {
	case '"', '\\', ':', '=', ' ', '\t', '\n', '\r', '\'':
		return true
	}
	return false
}
