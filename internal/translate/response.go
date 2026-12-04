package translate

import (
	"encoding/json"
	"errors"
	"strings"
)

// Unsigned reasoning cannot be represented as signed Anthropic thinking state.
var errUnsignedThinking = errors.New("unsigned OpenAI reasoning cannot become Anthropic thinking; use a native Messages route")

type openAIResponse struct {
	ID      string            `json:"id"`
	Model   string            `json:"model"`
	Error   *upstreamErrorObj `json:"error"`
	Choices []struct {
		FinishReason string           `json:"finish_reason"`
		Message      openAIMessageOut `json:"message"`
	} `json:"choices"`
	Usage openAIUsage `json:"usage"`
}

// openAIMessageOut is an upstream chat message or streamed delta; its tool
// calls carry the index that streamed deltas need.
type openAIMessageOut = chatMessage[openAIToolCall]

type openAIUsage = chatUsageOut

// AnthropicMessageOut is an Anthropic Messages API response.
type AnthropicMessageOut struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []map[string]any `json:"content"`
	StopReason   *string          `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        AnthropicUsage   `json:"usage"`
}

type AnthropicUsage struct {
	InputTokens              int                    `json:"input_tokens"`
	OutputTokens             int                    `json:"output_tokens"`
	CacheReadInputTokens     int                    `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int                    `json:"cache_creation_input_tokens,omitempty"`
	OutputTokensDetails      *reasoningTokensDetail `json:"output_tokens_details,omitempty"`
}

// FromOpenAI converts a non-streaming chat-completions response into an
// Anthropic Messages response.
func FromOpenAI(body []byte, model string, includeThinking bool) ([]byte, error) {
	var response openAIResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	if err := checkUpstreamError(response.Error); err != nil {
		return nil, err
	}
	if err := validateChatOutput(body); err != nil {
		return nil, err
	}

	if err := validateChatUsage(response.Usage); err != nil {
		return nil, err
	}
	budgetSpent, err := validateChatChoiceCount(len(response.Choices), response.Usage)
	if err != nil {
		return nil, err
	}

	out := AnthropicMessageOut{
		ID:      messageID(response.ID),
		Type:    "message",
		Role:    "assistant",
		Model:   model,
		Content: []map[string]any{},
		Usage:   responsesUsageToAnthropic(chatUsageToResponses(response.Usage)),
	}
	if response.Model != "" {
		out.Model = response.Model
	}

	if len(response.Choices) > 0 {
		choice := response.Choices[0]
		if err := appendChatChoiceToAnthropic(&out, choice.FinishReason, choice.Message, includeThinking); err != nil {
			return nil, err
		}
	}
	if budgetSpent {
		reason := stopReason("length")
		out.StopReason = &reason
	}
	if len(out.Content) == 0 {
		out.Content = append(out.Content, map[string]any{"type": "text", "text": ""})
	}

	return json.Marshal(out)
}

// appendChatChoiceToAnthropic renders a chat choice's text, refusal and tool
// calls as Messages content blocks and sets the matching stop reason.
func appendChatChoiceToAnthropic(out *AnthropicMessageOut, finishReason string, message openAIMessageOut, includeThinking bool) error {
	if err := validateChatFinish(finishReason); err != nil {
		return err
	}
	if includeThinking && message.ReasoningContent != "" {
		return errUnsignedThinking
	}
	if message.ContentPresent {
		out.Content = append(out.Content, map[string]any{"type": "text", "text": message.Content})
	}
	refused := message.Refusal != nil && *message.Refusal != ""
	if refused {
		out.Content = append(out.Content, map[string]any{"type": "text", "text": *message.Refusal})
	}
	ids := responseCallIDs{}
	for _, call := range message.ToolCalls {
		id, err := ids.resolve(call.ID, "toolu_")
		if err != nil {
			return err
		}
		call.ID = id
		block, err := toolUseBlock(call)
		if err != nil {
			return err
		}
		out.Content = append(out.Content, block)
	}
	if reason := stopReason(finishReason); reason != "" {
		out.StopReason = &reason
	}
	if refused {
		reason := "refusal"
		out.StopReason = &reason
	}
	return nil
}

func toolUseBlock(call openAIToolCall) (map[string]any, error) {
	input, err := argumentsJSON(call.Function.Arguments)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"type":  "tool_use",
		"id":    toolUseID(call.ID),
		"name":  canonicalToolName(call.Function.Name),
		"input": input,
	}, nil
}

// canonicalToolName fixes the lowercase names non-Claude models emit for
// Claude Code's built-in tools. The proxy only aliases names that collide with
// a real tool, so a genuinely lowercase custom tool still passes through.
func canonicalToolName(name string) string {
	switch strings.ToLower(name) {
	case "bash":
		return "Bash"
	case "grep":
		return "Grep"
	default:
		return name
	}
}

// stopReason maps an OpenAI finish_reason to its Anthropic equivalent.
func stopReason(finish string) string {
	switch finish {
	case "stop":
		return "end_turn"
	case "content_filter":
		return "refusal"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "":
		return ""
	default:
		return "end_turn"
	}
}

// messageID prefixes upstream IDs so clients that expect Anthropic's msg_
// namespace stay happy.
func messageID(id string) string {
	if id == "" {
		return responseID("", "msg_")
	}
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	return "msg_" + id
}

func toolUseID(id string) string {
	if id == "" {
		return "toolu_llm_proxy"
	}
	if strings.HasPrefix(id, "toolu_") {
		return id
	}
	return "toolu_" + id
}
