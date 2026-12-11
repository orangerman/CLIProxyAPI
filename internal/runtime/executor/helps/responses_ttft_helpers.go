package helps

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// IsResponsesTokenEvent reports whether the given OpenAI/xAI Responses API WebSocket or SSE event
// payload carries an actual output token, reasoning trace, tool call argument, or multimodal delta,
// according to the official Responses API streaming / websocket specification plus Codex-compatible private events.
func IsResponsesTokenEvent(payload []byte) bool {
	return classifyResponsesTokenEvent(payload) != ttftMetadata
}

func classifyResponsesTokenEvent(payload []byte) ttftEvent {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return ttftMetadata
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
	}

	eventType := ojson.GetBytesNoCopy(payload, "type").String()
	switch eventType {
	// Substantive text, reasoning, and tool argument streaming deltas
	case "response.reasoning_summary_text.delta",
		"response.reasoning.delta",
		"response.reasoning_text.delta",
		"response.output_text.delta",
		"response.text.delta",
		"response.function_call_arguments.delta",
		"response.custom_tool_call_input.delta",
		"response.code_interpreter_call_code.delta",
		"response.mcp_call_arguments.delta",
		"response.shell_call_command.delta",
		"response.refusal.delta",
		"response.audio.transcript.delta":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "delta").String()) > 0, ttftOutput)

	// Multimodal streaming deltas (audio and image generation preview)
	case "response.audio.delta":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "delta").String()) > 0 || len(ojson.GetBytesNoCopy(payload, "data").String()) > 0, ttftOutput)
	case "response.image_generation_call.partial_image":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "partial_image_b64").String()) > 0, ttftOutput)

	// Shell call command added event when command is populated upfront
	case "response.shell_call_command.added":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "command").String()) > 0, ttftOutput)

	// Single-chunk / non-stream completed items
	case "response.reasoning_summary_text.done",
		"response.reasoning_text.done",
		"response.output_text.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "text").String()) > 0, ttftFallback)
	case "response.refusal.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "refusal").String()) > 0, ttftFallback)
	case "response.function_call_arguments.done",
		"response.mcp_call_arguments.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "arguments").String()) > 0, ttftFallback)
	case "response.custom_tool_call_input.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "input").String()) > 0, ttftFallback)
	case "response.code_interpreter_call_code.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "code").String()) > 0, ttftFallback)
	case "response.shell_call_command.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "command").String()) > 0, ttftFallback)
	case "response.reasoning_summary_part.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "part.text").String()) > 0, ttftFallback)
	case "response.content_part.done":
		return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "part.text").String()) > 0 || len(ojson.GetBytesNoCopy(payload, "part.refusal").String()) > 0, ttftFallback)
	case "response.output_item.done":
		itemType := ojson.GetBytesNoCopy(payload, "item.type").String()
		switch itemType {
		case "function_call":
			return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "item.arguments").String()) > 0, ttftFallback)
		case "custom_tool_call":
			return ttftEventIf(len(ojson.GetBytesNoCopy(payload, "item.input").String()) > 0, ttftFallback)
		case "reasoning":
			for _, field := range []string{"item.summary", "item.content"} {
				for _, part := range ojson.GetBytesNoCopy(payload, field).Array() {
					text := part.Get("text")
					if text.Type == ojson.String && text.String() != "" {
						return ttftFallback
					}
				}
			}
		case "message":
			for _, content := range ojson.GetBytesNoCopy(payload, "item.content").Array() {
				if len(content.Get("text").String()) > 0 || len(content.Get("refusal").String()) > 0 {
					return ttftFallback
				}
			}
		}
		return ttftMetadata

	// Terminal events fallback to guarantee TTFT is never missed on truncated, failed, or fast turns
	case "response.completed",
		"response.done",
		"response.incomplete",
		"response.failed",
		"error":
		return ttftFallback

	// All other container lifecycles (added, created, in_progress, search state machines, metadata)
	default:
		return ttftMetadata
	}
}

func hasResponsesToolEvent(payload []byte) bool {
	if !bytes.Contains(payload, []byte("_call")) {
		return false
	}
	event := jsonPayload(payload)
	switch ojson.GetBytesNoCopy(event, "type").String() {
	case "response.output_item.added", "response.output_item.done":
		return strings.HasSuffix(ojson.GetBytesNoCopy(event, "item.type").String(), "_call")
	case "response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done",
		"response.mcp_call_arguments.delta", "response.mcp_call_arguments.done",
		"response.code_interpreter_call_code.delta", "response.code_interpreter_call_code.done",
		"response.shell_call_command.added", "response.shell_call_command.delta", "response.shell_call_command.done":
		return true
	}
	return false
}

// ObserveResponsesTokenEvent tracks first-token timing and streamed tool calls.
func ObserveResponsesTokenEvent(reporter *UsageReporter, payload []byte) {
	reporter.observeStreamEvent(payload, hasResponsesToolEvent, classifyResponsesTokenEvent)
}
