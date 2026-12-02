package cache

import (
	"crypto/sha256"
	"encoding/hex"

	"llm-gateway/gateway/internal/providers"
)

// BuildPrefixFamily: 计算请求前缀指纹(纯函数, 不修改请求)。
// The fingerprint covers model + tenant + all messages except the final user
// turn (the current question), so multi-turn conversations with a stable
// system prompt share a provider prompt cache, while different tenants or
// different system prompts never collide.
func BuildPrefixFamily(req providers.ChatCompletionRequest) string {
	h := sha256.New()
	h.Write([]byte(req.Model))
	h.Write([]byte(req.TenantID))
	// Conversation-stable identity: hash ONLY the system message(s) plus the
	// FIRST user message. Hashing the full history made the family change on
	// every turn (history grows), so prefix-affinity pins never matched and
	// multi-turn AUTO conversations visibly hopped models (2026-10-28).
	firstUser := true
	for _, m := range req.Messages {
		if m.Role == "system" {
			h.Write([]byte(m.Role))
			h.Write([]byte(m.Content))
			h.Write([]byte{0})
			continue
		}
		if m.Role == "user" && firstUser {
			h.Write([]byte(m.Role))
			h.Write([]byte(m.Content))
			h.Write([]byte{0})
			firstUser = false
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
