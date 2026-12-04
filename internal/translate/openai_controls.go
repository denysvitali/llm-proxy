package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// openAIControlSources lists every top-level field a translated OpenAI request
// may carry and the inbound dialect allowed to send it ("" means either).
// Any other non-null field is rejected as unrepresentable.
var openAIControlSources = map[string]string{
	"model": "", "temperature": "", "top_p": "", "stream": "", "tools": "", "tool_choice": "",
	"parallel_tool_calls": "", "store": "", "metadata": "", "user": "", "safety_identifier": "",
	"service_tier": "", "prompt_cache_key": "", "prompt_cache_retention": "",
	// Responses annotations that shape only the response or telemetry
	// (Codex sends include: ["reasoning.encrypted_content"] and a
	// client_metadata object on every turn). Neither can be produced on
	// the target wire, but the request is otherwise servable, so they
	// are dropped: a graceful loss beats failing the turn, matching how
	// backends without the annotation survive it natively.
	"include": "openai-responses", "client_metadata": "openai-responses",
	"messages": "openai-chat", "max_tokens": "openai-chat", "max_completion_tokens": "openai-chat",
	"n": "openai-chat", "stop": "openai-chat", "response_format": "openai-chat", "reasoning_effort": "openai-chat",
	"input": "openai-responses", "instructions": "openai-responses", "max_output_tokens": "openai-responses",
	"text": "openai-responses", "reasoning": "openai-responses",
}

// openAIControlHandlers validate and map present controls, in this order, so
// the first reported error is deterministic.
var openAIControlHandlers = []struct {
	name  string
	apply func(*openAIControlTranslation, json.RawMessage) error
}{
	{"tool_choice", (*openAIControlTranslation).toolChoice},
	{"n", (*openAIControlTranslation).n},
	{"temperature", (*openAIControlTranslation).temperature},
	{"stop", (*openAIControlTranslation).stop},
	{"parallel_tool_calls", (*openAIControlTranslation).parallelToolCalls},
	{"metadata", openAIHint("metadata")},
	{"user", openAIHint("user")},
	{"safety_identifier", openAIHint("safety_identifier")},
	{"service_tier", openAIHint("service_tier")},
	{"prompt_cache_key", openAIHint("prompt_cache_key")},
	{"prompt_cache_retention", openAIHint("prompt_cache_retention")},
	{"store", (*openAIControlTranslation).store},
	{"response_format", (*openAIControlTranslation).responseFormat},
	{"text", (*openAIControlTranslation).text},
	{"reasoning_effort", (*openAIControlTranslation).reasoningEffort},
	{"reasoning", (*openAIControlTranslation).reasoning},
}

// openAIControlTranslation carries one request's controls between handlers.
type openAIControlTranslation struct {
	fields         map[string]json.RawMessage
	out            map[string]json.RawMessage
	source, target string
}

func (c *openAIControlTranslation) present(name string) bool {
	raw, ok := c.fields[name]
	return ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func (c *openAIControlTranslation) reject(name string) error {
	return fmt.Errorf("%s cannot be represented when translating %s to %s", name, c.source, c.target)
}

// translatedOpenAIControls handles controls independently of message conversion.
// Native routes never call it: provider extensions remain upstream-owned there.
func translatedOpenAIControls(body []byte, source, target string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	c := &openAIControlTranslation{fields: fields, out: make(map[string]json.RawMessage), source: source, target: target}
	// Sorted so a request with several unsupported fields always names the same one.
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if !c.present(name) {
			continue
		}
		allowed, known := openAIControlSources[name]
		if !known || (allowed != "" && allowed != source) {
			return nil, c.reject(name)
		}
	}
	if source == "openai-chat" {
		if err := validateChatRequestFields(fields); err != nil {
			return nil, err
		}
	}
	for _, handler := range openAIControlHandlers {
		if !c.present(handler.name) {
			continue
		}
		if err := handler.apply(c, fields[handler.name]); err != nil {
			return nil, err
		}
	}
	return c.out, nil
}

func (c *openAIControlTranslation) toolChoice(raw json.RawMessage) error {
	return validateOpenAIToolChoice(raw, c.source)
}

func (c *openAIControlTranslation) n(raw json.RawMessage) error {
	var n int
	if json.Unmarshal(raw, &n) != nil || n != 1 {
		return fmt.Errorf("translated requests support only n=1")
	}
	return nil
}

func (c *openAIControlTranslation) temperature(raw json.RawMessage) error {
	if c.target != "anthropic" {
		return nil
	}
	var temperature float64
	if json.Unmarshal(raw, &temperature) != nil || temperature > 1 {
		return fmt.Errorf("temperature must be at most 1 on the Messages wire")
	}
	return nil
}

func (c *openAIControlTranslation) stop(raw json.RawMessage) error {
	var stops []string
	if text, ok := plainString(raw); ok {
		stops = []string{text}
	} else if json.Unmarshal(raw, &stops) != nil || stops == nil {
		return fmt.Errorf("stop must be a string or an array of strings")
	}
	if c.target != "anthropic" {
		return c.reject("stop")
	}
	c.out["stop_sequences"] = mustMarshal(stops)
	return nil
}

func (c *openAIControlTranslation) parallelToolCalls(raw json.RawMessage) error {
	var parallel bool
	if json.Unmarshal(raw, &parallel) != nil {
		return fmt.Errorf("parallel_tool_calls must be a boolean")
	}
	if c.target == "anthropic" {
		c.out["disable_parallel_tool_use"] = mustMarshal(!parallel)
	} else {
		c.out["parallel_tool_calls"] = raw
	}
	return nil
}

// openAIHint passes an identity, routing, or cache hint through between
// OpenAI shapes. Codex sends these on every turn; they have no Messages
// counterpart and do not change what is computed, so they are dropped rather
// than failing the request.
func openAIHint(name string) func(*openAIControlTranslation, json.RawMessage) error {
	return func(c *openAIControlTranslation, raw json.RawMessage) error {
		if c.target != "anthropic" {
			c.out[name] = raw
		}
		return nil
	}
}

func (c *openAIControlTranslation) store(raw json.RawMessage) error {
	var store bool
	if json.Unmarshal(raw, &store) != nil {
		return fmt.Errorf("store must be a boolean")
	}
	// store:false (always sent by Codex) is what Messages does anyway;
	// only a request to persist the response is unrepresentable.
	if c.target == "anthropic" {
		if store {
			return c.reject("store")
		}
		return nil
	}
	c.out["store"] = raw
	return nil
}

func (c *openAIControlTranslation) responseFormat(raw json.RawMessage) error {
	if c.target != "openai-responses" {
		return c.reject("response_format")
	}
	format, err := chatFormatToResponses(raw)
	if err != nil {
		return err
	}
	c.out["text"] = mustMarshal(map[string]json.RawMessage{"format": format})
	return nil
}

func (c *openAIControlTranslation) text(raw json.RawMessage) error {
	if c.target != "openai-chat" {
		return c.reject("text")
	}
	var text struct {
		Format json.RawMessage `json:"format"`
	}
	if err := decodeContentPart(raw, &text); err != nil || len(text.Format) == 0 {
		return fmt.Errorf("translated text control requires only a format field")
	}
	format, err := responsesFormatToChat(text.Format)
	if err != nil {
		return err
	}
	c.out["response_format"] = format
	return nil
}

func (c *openAIControlTranslation) reasoningEffort(raw json.RawMessage) error {
	if c.target != "openai-responses" {
		return c.reject("reasoning_effort")
	}
	if _, ok := plainString(raw); !ok {
		return fmt.Errorf("reasoning_effort must be a string")
	}
	c.out["reasoning"] = mustMarshal(map[string]json.RawMessage{"effort": raw})
	return nil
}

func (c *openAIControlTranslation) reasoning(raw json.RawMessage) error {
	var allowed map[string]json.RawMessage
	if err := decodeContentPart(raw, &allowed); err != nil || allowed == nil {
		return fmt.Errorf("translated reasoning requires an object")
	}
	// Extra reasoning knobs are dropped key by key so only genuinely
	// unmappable controls fail: summary ("auto" from Codex) has no chat
	// counterpart and its absence changes nothing on the wire.
	for key := range allowed {
		switch key {
		case "effort", "summary":
		default:
			return fmt.Errorf("translated reasoning supports only effort and summary; %q cannot be mapped", key)
		}
	}
	effortRaw, ok := allowed["effort"]
	if !ok {
		return nil
	}
	var effort string
	if err := json.Unmarshal(effortRaw, &effort); err != nil {
		return fmt.Errorf("reasoning.effort must be a string")
	}
	// Messages has no portable effort control (output_config is not
	// accepted by every Anthropic-compatible backend, and minimal or
	// xhigh have no counterpart), so effort is a hint dropped there.
	if c.target == "openai-chat" {
		c.out["reasoning_effort"] = mustMarshal(effort)
	}
	return nil
}

func validateOpenAIToolChoice(raw json.RawMessage, source string) error {
	if choice, ok := plainString(raw); ok {
		switch choice {
		case "auto", "none", "required":
			return nil
		default:
			return fmt.Errorf("unsupported tool_choice %q", choice)
		}
	}
	var choice struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Function  *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := decodeContentPart(raw, &choice); err != nil || choice.Type != "function" {
		return fmt.Errorf("translated tool_choice requires auto, none, required, or a named function")
	}
	if source == "openai-chat" {
		if choice.Function == nil || choice.Function.Name == "" || choice.Name != "" || choice.Namespace != "" {
			return fmt.Errorf("chat tool_choice requires function.name")
		}
	} else if choice.Name == "" || choice.Function != nil {
		return fmt.Errorf("responses tool_choice requires name")
	}
	return nil
}

func marshalWithOpenAIControls(request any, controls map[string]json.RawMessage) ([]byte, error) {
	body, err := json.Marshal(request)
	if err != nil || len(controls) == 0 {
		return body, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for key, value := range controls {
		if key == "disable_parallel_tool_use" {
			choice := make(map[string]json.RawMessage)
			if raw := fields["tool_choice"]; len(raw) > 0 {
				if err := json.Unmarshal(raw, &choice); err != nil {
					return nil, err
				}
			} else {
				choice["type"] = mustMarshal("auto")
			}
			// The none choice already prohibits every tool call; it does not
			// accept the parallel flag on the Messages wire.
			if string(choice["type"]) != `"none"` {
				choice[key] = value
			}
			fields["tool_choice"] = mustMarshal(choice)
			continue
		}
		fields[key] = value
	}
	return json.Marshal(fields)
}

func chatFormatToResponses(raw json.RawMessage) (json.RawMessage, error) {
	var format struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"json_schema"`
	}
	if err := decodeContentPart(raw, &format); err != nil {
		return nil, fmt.Errorf("unsupported response_format: %w", err)
	}
	switch format.Type {
	case "text", "json_object":
		if len(format.Schema) > 0 {
			return nil, fmt.Errorf("json_schema requires response_format type json_schema")
		}
		return raw, nil
	case "json_schema":
		var schema map[string]json.RawMessage
		if err := json.Unmarshal(format.Schema, &schema); err != nil || schema == nil {
			return nil, fmt.Errorf("json_schema must be an object")
		}
		if err := validateOutputSchema(schema); err != nil {
			return nil, err
		}
		schema["type"] = mustMarshal("json_schema")
		return json.Marshal(schema)
	default:
		return nil, fmt.Errorf("unsupported response_format type %q", format.Type)
	}
}

func responsesFormatToChat(raw json.RawMessage) (json.RawMessage, error) {
	var format map[string]json.RawMessage
	if err := json.Unmarshal(raw, &format); err != nil || format == nil {
		return nil, fmt.Errorf("text.format must be an object")
	}
	var kind string
	if err := json.Unmarshal(format["type"], &kind); err != nil {
		return nil, fmt.Errorf("text.format requires a type")
	}
	if kind == "text" || kind == "json_object" {
		if len(format) != 1 {
			return nil, fmt.Errorf("unsupported text.format fields")
		}
		return raw, nil
	}
	if kind != "json_schema" {
		return nil, fmt.Errorf("unsupported text.format type %q", kind)
	}
	delete(format, "type")
	if err := validateOutputSchema(format); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"type": kind, "json_schema": format})
}

func validateOutputSchema(fields map[string]json.RawMessage) error {
	for name := range fields {
		switch name {
		case "name", "description", "schema", "strict":
		default:
			return fmt.Errorf("unsupported output schema field %q", name)
		}
	}
	if name, ok := plainString(fields["name"]); !ok || name == "" {
		return fmt.Errorf("output schema requires a non-empty name")
	}
	if len(fields["schema"]) == 0 {
		return fmt.Errorf("output schema requires schema")
	}
	if _, err := sanitizeSchema(fields["schema"]); err != nil {
		return err
	}
	if raw, ok := fields["strict"]; ok {
		var strict bool
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &strict) != nil {
			return fmt.Errorf("output schema strict must be a boolean")
		}
	}
	return nil
}
