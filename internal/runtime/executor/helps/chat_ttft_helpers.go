package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsChatTokenEvent reports whether the given OpenAI-compatible Chat Completions SSE or JSON chunk
// carries substantive output token content (such as text delta, reasoning content, or tool call arguments).
// It filters out container metadata, role announcements, and empty delta frames.
func IsChatTokenEvent(payload []byte) bool {
	return classifyChatTokenEvent(payload) != ttftMetadata
}

func classifyChatTokenEvent(payload []byte) ttftEvent {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return ttftMetadata
	}

	// Handle SSE stream terminal marker
	if bytes.Equal(payload, []byte("data: [DONE]")) || bytes.Equal(payload, []byte("[DONE]")) {
		return ttftFallback
	}

	// Handle SSE line format (e.g., "data: {...}")
	if bytes.HasPrefix(payload, []byte("data:")) {
		prefixLen := len("data:")
		if bytes.HasPrefix(payload, []byte("data: ")) {
			prefixLen = len("data: ")
		}
		payload = bytes.TrimSpace(payload[prefixLen:])
		if len(payload) == 0 {
			return ttftMetadata
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			return ttftFallback
		}
	}

	// Terminal error envelope fallback
	if ojson.GetBytesNoCopy(payload, "error.message").Exists() || ojson.GetBytesNoCopy(payload, "error").Exists() {
		return ttftFallback
	}

	choices := ojson.GetBytesNoCopy(payload, "choices").Array()
	if len(choices) == 0 {
		return ttftMetadata
	}

	for _, choice := range choices {
		// Streaming delta checks
		delta := choice.Get("delta")
		if delta.Exists() {
			if len(delta.Get("content").String()) > 0 {
				return ttftOutput
			}
			if len(delta.Get("reasoning_content").String()) > 0 {
				return ttftOutput
			}
			if len(delta.Get("reasoning").String()) > 0 {
				return ttftOutput
			}
			if len(delta.Get("refusal").String()) > 0 {
				return ttftOutput
			}
			for _, tc := range delta.Get("tool_calls").Array() {
				if len(tc.Get("function.arguments").String()) > 0 || len(tc.Get("function.name").String()) > 0 {
					return ttftOutput
				}
				if len(tc.Get("custom.input").String()) > 0 {
					return ttftOutput
				}
			}
		}

		// Non-streaming / completed message fallback
		message := choice.Get("message")
		if message.Exists() {
			if len(message.Get("content").String()) > 0 {
				return ttftFallback
			}
			if len(message.Get("reasoning_content").String()) > 0 {
				return ttftFallback
			}
			if len(message.Get("refusal").String()) > 0 {
				return ttftFallback
			}
			for _, tc := range message.Get("tool_calls").Array() {
				if len(tc.Get("function.arguments").String()) > 0 || len(tc.Get("function.name").String()) > 0 {
					return ttftFallback
				}
			}
		}

		// Finish reason terminal fallback
		if len(choice.Get("finish_reason").String()) > 0 {
			return ttftFallback
		}
	}

	return ttftMetadata
}

func hasChatToolEvent(payload []byte) bool {
	if !bytes.Contains(payload, []byte("_call")) {
		return false
	}
	for _, choice := range ojson.GetBytesNoCopy(jsonPayload(payload), "choices").Array() {
		switch choice.Get("finish_reason").String() {
		case "tool_calls", "function_call":
			return true
		}
		delta := choice.Get("delta")
		if delta.Get("function_call").IsObject() || len(delta.Get("tool_calls").Array()) > 0 {
			return true
		}
	}
	return false
}

// ObserveChatTokenEvent tracks first-token timing and streamed tool calls.
func ObserveChatTokenEvent(reporter *UsageReporter, payload []byte) {
	reporter.observeStreamEvent(payload, hasChatToolEvent, classifyChatTokenEvent)
}
