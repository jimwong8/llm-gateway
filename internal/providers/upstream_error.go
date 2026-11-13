package providers

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type upstreamHTTPError struct {
	statusCode int
	message    string
	retryAfter time.Duration
}

func (e upstreamHTTPError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("upstream http %d: %s", e.statusCode, e.message)
	}
	return fmt.Sprintf("upstream http %d", e.statusCode)
}

func (e upstreamHTTPError) HTTPStatusCode() int { return e.statusCode }

// RetryAfter 是上游在 429/503 上给的恢复等待时间(秒或 HTTP 日期)。
// 0 表示上游没给，调用方应回退到自己的退避策略。
func (e upstreamHTTPError) RetryAfter() time.Duration { return e.retryAfter }

// parseRetryAfter 支持两种格式: 秒数("77892") 与 HTTP-date。
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n <= 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	// 部分上游用 RFC1123(以 UTC 结尾) 而不是 GMT
	if t, err := time.Parse(time.RFC1123, v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func newUpstreamHTTPError(statusCode int, message string, retryAfter ...time.Duration) upstreamHTTPError {
	var ra time.Duration
	if len(retryAfter) > 0 {
		ra = retryAfter[0]
	}
	return upstreamHTTPError{statusCode: statusCode, message: message, retryAfter: ra}
}
