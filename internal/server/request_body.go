package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/jsonscan"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

type requestEnvelope struct {
	Model               string
	Stream              bool
	modelSpan, messages jsonscan.Value
	shape               *shape.Node
	controls            translate.GenerationControls
}

// decodeEnvelope validates routing and collects views into the original
// bytes. Native routes use the model span even when the key was escaped.
func decodeEnvelope(body []byte) (requestEnvelope, error) {
	var env requestEnvelope
	document := jsonscan.Parse(body)
	if document.Kind() != '{' {
		return env, fmt.Errorf("request body must be a JSON object")
	}
	seenStream := false
	obj := shape.NewObject()
	for key, value := range document.Children() {
		obj.Add(key, value)
		switch {
		case strings.EqualFold(key, "model"):
			if key != "model" || env.modelSpan.Kind() != 0 {
				return env, fmt.Errorf("model must appear once with exact lowercase spelling")
			}
			if value.Kind() != '"' || json.Unmarshal(value.Bytes(), &env.Model) != nil {
				return env, fmt.Errorf("model must be a string")
			}
			env.modelSpan = value
		case strings.EqualFold(key, "stream"):
			if key != "stream" || seenStream {
				return env, fmt.Errorf("stream must appear once with exact lowercase spelling")
			}
			if value.Kind() != 't' && value.Kind() != 'f' {
				return env, fmt.Errorf("stream must be a boolean")
			}
			env.Stream = value.Kind() == 't'
			seenStream = true
		case strings.EqualFold(key, "messages"):
			env.messages = value
		default:
			env.controls.Set(key, value.Bytes())
		}
	}
	if strings.TrimSpace(env.Model) == "" {
		return env, fmt.Errorf("model is required")
	}
	env.shape = obj.Node
	return env, nil
}

// Only the final message can contain new tool errors in a replayed history.
func lastMessage(messages jsonscan.Value) ([]byte, error) {
	if messages.Kind() != 0 && messages.Kind() != 'n' && messages.Kind() != '[' {
		return nil, fmt.Errorf("messages must be a non-empty array")
	}
	var last []byte
	for _, msg := range messages.Children() {
		if msg.Kind() != '{' {
			return nil, fmt.Errorf("each message must be an object")
		}
		last = msg.Bytes()
	}
	if last == nil {
		return nil, fmt.Errorf("request contains no messages")
	}
	return last, nil
}

// replaceModel preserves every byte outside the validated top-level model.
func replaceModel(body []byte, span jsonscan.Value, model string) ([]byte, error) {
	if span.Kind() != '"' {
		return nil, fmt.Errorf("missing model span")
	}
	start, end := span.Start(), span.Start()+len(span.Bytes())
	quoted, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(body)-(end-start)+len(quoted))
	out = append(out, body[:start]...)
	out = append(out, quoted...)
	out = append(out, body[end:]...)
	return out, nil
}

// clampTopLevelInts lowers each named top-level integer above limit to limit,
// preserving every other byte. Absent fields, non-integers, and values within
// the limit are left alone; it reports whether anything changed.
func clampTopLevelInts(body []byte, names []string, limit int64) ([]byte, bool) {
	if limit <= 0 {
		return body, false
	}
	doc := jsonscan.Parse(body)
	if doc.Kind() != '{' {
		return body, false
	}
	var spans []jsonscan.Value
	for key, field := range doc.Children() {
		var value int64
		if slices.Contains(names, key) && json.Unmarshal(field.Bytes(), &value) == nil && value > limit {
			spans = append(spans, field)
		}
	}
	if len(spans) == 0 {
		return body, false
	}
	replacement := []byte(fmt.Sprint(limit))
	out := make([]byte, 0, len(body))
	last := 0
	for _, s := range spans {
		out = append(out, body[last:s.Start()]...)
		out = append(out, replacement...)
		last = s.Start() + len(s.Bytes())
	}
	return append(out, body[last:]...), true
}

// readBody enforces the configured maximum request body size.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	// Bound the initial allocation even when Content-Length is untrusted.
	var buf bytes.Buffer
	if r.ContentLength > 0 && s.cfg.Server.MaxBodyBytes > 0 {
		buf.Grow(int(min(r.ContentLength, s.cfg.Server.MaxBodyBytes, 1<<20)) + bytes.MinRead)
	}
	_, err := buf.ReadFrom(io.LimitReader(r.Body, s.cfg.Server.MaxBodyBytes+1))
	body := buf.Bytes()
	if err != nil || bodyTooLarge(body, s.cfg.Server.MaxBodyBytes) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return nil, false
	}
	return body, true
}
