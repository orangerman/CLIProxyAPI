package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsGeminiTokenEvent reports whether a Google Gemini / Antigravity streaming chunk carries
// substantive output token content (such as text parts, thought traces, or function calls).
// It filters out metadata-only chunks (e.g. standalone usageMetadata) and empty parts.
func IsGeminiTokenEvent(payload []byte) bool {
	return classifyGeminiTokenEvent(payload) != ttftMetadata
}

func classifyGeminiTokenEvent(payload []byte) ttftEvent {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return ttftMetadata
	}

	// Strip "data:" SSE prefix if present
	if bytes.HasPrefix(payload, []byte("data:")) {
		prefixLen := len("data:")
		if bytes.HasPrefix(payload, []byte("data: ")) {
			prefixLen = len("data: ")
		}
		payload = bytes.TrimSpace(payload[prefixLen:])
		if len(payload) == 0 {
			return ttftMetadata
		}
	}

	// Terminal error fallback
	if ojson.GetBytesNoCopy(payload, "error.message").Exists() || ojson.GetBytesNoCopy(payload, "error").Exists() || ojson.GetBytesNoCopy(payload, "response.error").Exists() {
		return ttftFallback
	}

	candidatesNode := ojson.GetBytesNoCopy(payload, "candidates")
	if !candidatesNode.Exists() {
		candidatesNode = ojson.GetBytesNoCopy(payload, "response.candidates")
	}
	candidates := candidatesNode.Array()
	if len(candidates) == 0 {
		return ttftMetadata
	}

	for _, candidate := range candidates {
		// A first frame that already contains the finish reason supplies TTFT only.
		finished := candidate.Get("finishReason").String() != ""
		if finished {
			return ttftFallback
		}
		// Inspect content parts
		parts := candidate.Get("content.parts").Array()
		for _, part := range parts {
			if len(part.Get("text").String()) > 0 {
				return ttftOutput
			}
			if len(part.Get("thoughtText").String()) > 0 {
				return ttftOutput
			}
			if thought := part.Get("thought"); thought.Type == ojson.String && len(thought.String()) > 0 {
				return ttftOutput
			}
			if len(part.Get("functionCall.name").String()) > 0 {
				return ttftOutput
			}
			if len(part.Get("inlineData.data").String()) > 0 {
				return ttftOutput
			}
		}
	}

	return ttftMetadata
}

func hasGeminiToolEvent(payload []byte) bool {
	if !bytes.Contains(payload, []byte(`"functionCall"`)) {
		return false
	}
	event := jsonPayload(payload)
	candidates := ojson.GetBytesNoCopy(event, "candidates")
	if !candidates.Exists() {
		candidates = ojson.GetBytesNoCopy(event, "response.candidates")
	}
	for _, candidate := range candidates.Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if part.Get("functionCall").IsObject() {
				return true
			}
		}
	}
	return false
}

// ObserveGeminiTokenEvent tracks first-token timing and streamed tool calls.
func ObserveGeminiTokenEvent(reporter *UsageReporter, payload []byte) {
	reporter.observeStreamEvent(payload, hasGeminiToolEvent, classifyGeminiTokenEvent)
}
