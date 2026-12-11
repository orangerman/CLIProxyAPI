package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsClaudeTokenEvent reports whether an Anthropic Messages SSE chunk carries
// substantive output token content (such as text delta, thinking delta, or tool input delta).
// It filters out message_start, ping, content_block_stop, and empty containers.
func IsClaudeTokenEvent(payload []byte) bool {
	return classifyClaudeTokenEvent(payload) != ttftMetadata
}

func classifyClaudeTokenEvent(payload []byte) ttftEvent {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return ttftMetadata
	}

	// Strip "event: ..." line if present in multi-line SSE buffer
	if bytes.HasPrefix(payload, []byte("event:")) {
		if idx := bytes.IndexByte(payload, '\n'); idx != -1 {
			payload = bytes.TrimSpace(payload[idx+1:])
		}
	}

	// Handle SSE data line prefix (e.g., "data: {...}")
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

	eventType := ojson.GetBytesNoCopy(payload, "type").String()
	switch eventType {
	// Substantive streaming block deltas
	case "content_block_delta":
		delta := ojson.GetBytesNoCopy(payload, "delta")
		if len(delta.Get("text").String()) > 0 {
			return ttftOutput
		}
		if len(delta.Get("thinking").String()) > 0 {
			return ttftOutput
		}
		if len(delta.Get("partial_json").String()) > 0 {
			return ttftOutput
		}
		if len(delta.Get("signature").String()) > 0 {
			return ttftOutput
		}
		return ttftMetadata

	// Initial block start when populated upfront
	case "content_block_start":
		cb := ojson.GetBytesNoCopy(payload, "content_block")
		if len(cb.Get("text").String()) > 0 || len(cb.Get("thinking").String()) > 0 {
			return ttftOutput
		}
		return ttftMetadata

	// Terminal completion events fallback
	case "message_delta":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "delta.stop_reason").String()) > 0, ttftFallback)
	case "message_stop", "error":
		return ttftFallback

	// Handshake metadata and container boundaries
	case "message_start", "ping", "content_block_stop":
		return ttftMetadata

	default:
		// Non-streaming / complete message payload fallback
		if ojson.GetBytesNoCopy(payload, "content").IsArray() {
			for _, block := range ojson.GetBytesNoCopy(payload, "content").Array() {
				if len(block.Get("text").String()) > 0 || len(block.Get("thinking").String()) > 0 {
					return ttftFallback
				}
				if block.Get("type").String() == "tool_use" && len(block.Get("name").String()) > 0 {
					return ttftFallback
				}
			}
		}
		return ttftMetadata
	}
}

func hasClaudeToolEvent(payload []byte) bool {
	if !bytes.Contains(payload, []byte("tool_use")) && !bytes.Contains(payload, []byte("partial_json")) {
		return false
	}
	event := bytes.TrimSpace(payload)
	if bytes.HasPrefix(event, []byte("event:")) {
		_, event, _ = bytes.Cut(event, []byte("\n"))
	}
	event = jsonPayload(event)
	switch ojson.GetBytesNoCopy(event, "type").String() {
	case "content_block_start":
		switch ojson.GetBytesNoCopy(event, "content_block.type").String() {
		case "tool_use", "server_tool_use", "mcp_tool_use":
			return true
		}
	case "content_block_delta":
		return ojson.GetBytesNoCopy(event, "delta.partial_json").Exists()
	case "message_delta":
		return ojson.GetBytesNoCopy(event, "delta.stop_reason").String() == "tool_use"
	}
	return false
}

// ObserveClaudeTokenEvent tracks first-token timing and streamed tool calls.
func ObserveClaudeTokenEvent(reporter *UsageReporter, payload []byte) {
	reporter.observeStreamEvent(payload, hasClaudeToolEvent, classifyClaudeTokenEvent)
}
