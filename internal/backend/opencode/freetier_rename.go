package opencode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Free-tier requests rename caller tools to OpenCode's lowercase names (see
// spoofToolName). This file holds the reverse direction: mapping tool calls in
// responses back to the caller's original names.

// computeToolNameMap returns the reverse mapping (OpenCode lowercased name ->
// caller's original name) for the user's tools.
func computeToolNameMap(raw []byte) map[string]string {
	m := map[string]string{}
	for _, name := range userToolNames(raw) {
		lower := strings.ToLower(name)
		if isOpenCodeTool(lower) {
			m[lower] = name
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// userToolNames extracts tool names from a (possibly Anthropic- or OpenAI-
// shaped) request body: both function.name and top-level name of each tool.
func userToolNames(raw []byte) []string {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil
	}
	tools, ok := decodeAs[[]map[string]any](body["tools"])
	if !ok {
		return nil
	}
	var out []string
	for _, t := range tools {
		if fn, ok := t["function"].(map[string]any); ok {
			if n, _ := fn["name"].(string); n != "" {
				out = append(out, n)
			}
		}
		if n, _ := t["name"].(string); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// renameToolCallsInJSON renames OpenCode tool-call names back to the
// caller's original names in a buffered Chat (choices[].message.tool_calls)
// or Anthropic (content[] tool_use blocks) response. Bodies that are not JSON
// or contain no tool calls are returned unchanged.
func renameToolCallsInJSON(body []byte, m map[string]string) []byte {
	if len(m) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	renameChoiceToolCalls(obj, "message", m)
	content, _ := obj["content"].([]any)
	for _, block := range content {
		renameToolUse(block, m)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// renameToolCallsInChunk renames tool calls in one stream event: Chat chunks
// carry them under choices[].delta, Anthropic content_block_start events as a
// tool_use content_block.
func renameToolCallsInChunk(obj map[string]any, m map[string]string) {
	if len(m) == 0 {
		return
	}
	renameChoiceToolCalls(obj, "delta", m)
	renameToolUse(obj["content_block"], m)
}

// renameChoiceToolCalls renames tool calls in place under
// choices[].<field>.tool_calls[].function.name, where field is "message" for
// whole responses and "delta" for stream chunks.
func renameChoiceToolCalls(obj map[string]any, field string, m map[string]string) {
	choices, _ := obj["choices"].([]any)
	for _, c := range choices {
		cm, _ := c.(map[string]any)
		msg, _ := cm[field].(map[string]any)
		calls, _ := msg["tool_calls"].([]any)
		for _, tc := range calls {
			cm, _ := tc.(map[string]any)
			fn, _ := cm["function"].(map[string]any)
			renameNamed(fn, m)
		}
	}
}

// renameToolUse renames an Anthropic tool_use block in place.
func renameToolUse(block any, m map[string]string) {
	bm, _ := block.(map[string]any)
	if bm["type"] == "tool_use" {
		renameNamed(bm, m)
	}
}

func renameNamed(obj map[string]any, m map[string]string) {
	name, _ := obj["name"].(string)
	if orig, ok := m[name]; ok && name != "" {
		obj["name"] = orig
	}
}

// toolNameRenamingReader wraps an SSE stream and renames OpenCode tool-call
// names in data lines back to the caller's original names.
type toolNameRenamingReader struct {
	src    *bufio.Reader
	closer io.Closer
	m      map[string]string
	buf    []byte
	state  renameSourceState
}

// renameSourceState tracks whether the wrapped source can produce more lines.
// Buffered output is drained independently of this state.
//
//	from             event                                         to
//	renameSourceOpen  ReadString returns a line without error       renameSourceOpen
//	renameSourceOpen  ReadString returns a final line with io.EOF   renameSourceDone
//	renameSourceOpen  ReadString returns no data and any error      renameSourceDone
//	renameSourceDone  (terminal; Read reports io.EOF once drained)
//
// A partial line with a non-EOF error stays renameSourceOpen; the next read
// observes the sticky error with no data.
type renameSourceState int

const (
	renameSourceOpen renameSourceState = iota
	renameSourceDone
)

func (s renameSourceState) String() string {
	switch s {
	case renameSourceOpen:
		return "open"
	case renameSourceDone:
		return "done"
	default:
		return fmt.Sprintf("renameSourceState(%d)", int(s))
	}
}

func newToolNameRenamingReader(r io.Reader, m map[string]string) *toolNameRenamingReader {
	tr := &toolNameRenamingReader{src: bufio.NewReader(r), m: m}
	if c, ok := r.(io.Closer); ok {
		tr.closer = c
	}
	return tr
}

func (r *toolNameRenamingReader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 && r.state == renameSourceOpen {
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	if len(r.buf) == 0 {
		if r.state == renameSourceDone {
			return 0, io.EOF
		}
		return 0, nil
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	// With the buffer drained at EOF, the next Read reports io.EOF.
	return n, nil
}

// fill buffers the next source line with tool calls renamed, advancing state
// per the renameSourceState table. It returns the source error only when no
// data came with it.
func (r *toolNameRenamingReader) fill() error {
	line, err := r.src.ReadString('\n')
	if err != nil && line == "" {
		r.state = renameSourceDone
		return err
	}
	if err == io.EOF {
		r.state = renameSourceDone
	}
	r.buf = append(r.buf, renameDataLine(line, r.m)...)
	return nil
}

// renameDataLine rewrites one SSE data line carrying a JSON chunk; every other
// line (and any undecodable payload) is returned unchanged.
func renameDataLine(line string, m map[string]string) string {
	payload, ok := sseData(line)
	if !ok || payload == "[DONE]" {
		return line
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil {
		return line
	}
	renameToolCallsInChunk(obj, m)
	encoded, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	return "data: " + string(encoded) + "\n"
}

func (r *toolNameRenamingReader) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

// sseData extracts the payload from one SSE line. ok is false for blank,
// comment, and non-data lines.
func sseData(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" {
		return "", false
	}
	return payload, true
}
