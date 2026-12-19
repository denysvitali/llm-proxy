package translate

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/jsonscan"
)

// validatedFields indexes the original wire values for translation and
// checks generation controls in the same pass. Values borrow body.
func validatedFields(body []byte, dialect string) (map[string]json.RawMessage, error) {
	doc := jsonscan.Parse(body)
	if doc.Kind() != '{' {
		return nil, fmt.Errorf("request body must be a JSON object")
	}
	var controls GenerationControls
	fields := make(map[string]json.RawMessage)
	for key, value := range doc.Children() {
		controls.Set(key, value.Bytes())
		fields[key] = value.Bytes()
	}
	return fields, controls.Validate(dialect)
}

// GenerationControls holds raw numeric fields so explicit nulls and zero
// values can be checked according to the inbound protocol.
type GenerationControls struct {
	MaxTokens           json.RawMessage `json:"max_tokens"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	MaxOutputTokens     json.RawMessage `json:"max_output_tokens"`
	Temperature         json.RawMessage `json:"temperature"`
	TopP                json.RawMessage `json:"top_p"`
	TopK                json.RawMessage `json:"top_k"`
}

// Set collects one validated field, matching encoding/json's case folding.
func (fields *GenerationControls) Set(key string, value []byte) {
	switch {
	case strings.EqualFold(key, "max_tokens"):
		fields.MaxTokens = value
	case strings.EqualFold(key, "max_completion_tokens"):
		fields.MaxCompletionTokens = value
	case strings.EqualFold(key, "max_output_tokens"):
		fields.MaxOutputTokens = value
	case strings.EqualFold(key, "temperature"):
		fields.Temperature = value
	case strings.EqualFold(key, "top_p"):
		fields.TopP = value
	case strings.EqualFold(key, "top_k"):
		fields.TopK = value
	}
}

func (fields GenerationControls) Validate(dialect string) error {
	anthropic := dialect == "anthropic"
	// Only standard controls for the inbound API belong to this validation.
	// Other names may be provider-specific extensions on native routes.
	switch dialect {
	case "anthropic":
		fields.MaxCompletionTokens, fields.MaxOutputTokens = nil, nil
	case "openai-chat":
		fields.MaxOutputTokens, fields.TopK = nil, nil
	case "openai-responses":
		fields.MaxTokens, fields.MaxCompletionTokens, fields.TopK = nil, nil, nil
	default:
		return fmt.Errorf("unsupported request dialect %q", dialect)
	}
	for _, field := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"max_tokens", fields.MaxTokens},
		{"max_completion_tokens", fields.MaxCompletionTokens},
		{"max_output_tokens", fields.MaxOutputTokens},
		{"top_k", fields.TopK},
	} {
		if len(field.raw) == 0 || !anthropic && string(field.raw) == "null" {
			continue
		}
		minimum := 1
		if field.name == "top_k" {
			minimum = 0
		}
		var value int
		if string(field.raw) == "null" || json.Unmarshal(field.raw, &value) != nil || value < minimum {
			return fmt.Errorf("%s must be an integer greater than or equal to %d", field.name, minimum)
		}
	}
	maxTemperature := 2.0
	if anthropic {
		maxTemperature = 1
	}
	for _, field := range []struct {
		name string
		raw  json.RawMessage
		max  float64
	}{
		{"temperature", fields.Temperature, maxTemperature},
		{"top_p", fields.TopP, 1},
	} {
		if len(field.raw) == 0 || !anthropic && string(field.raw) == "null" {
			continue
		}
		var value float64
		if string(field.raw) == "null" || json.Unmarshal(field.raw, &value) != nil || value < 0 || value > field.max {
			return fmt.Errorf("%s must be a number between 0 and %g", field.name, field.max)
		}
	}
	return nil
}
