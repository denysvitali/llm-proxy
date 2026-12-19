package server

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

// handleMessages serves POST /v1/messages (Anthropic Messages API). Requests
// are forwarded natively when the routed backend speaks Anthropic, otherwise
// they are translated to the best wire format the backend supports and the
// response is translated back so clients always see pure Anthropic.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.handleInference(w, r, backend.KindAnthropic, anthropicDialect())
}

// relayAnthropicUpstreamError forwards a non-2xx native upstream response to
// the client: the upstream body verbatim (capped at maxErrorRelay) when there
// is one, an Anthropic-shaped error derived from the status otherwise.
func relayAnthropicUpstreamError(w http.ResponseWriter, resp *backend.Response) {
	copyUpstreamRetryAfter(w.Header(), resp.Header)
	data, _ := readAll(resp.Body, maxErrorRelay)
	if len(data) > 0 {
		if contentType := resp.Header.Get("Content-Type"); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(data)
		return
	}
	writeAnthropicError(w, resp.Status, anthropicErrorType(resp.Status),
		fmt.Sprintf("upstream request failed with status %d", resp.Status))
}

// handleCountTokens serves POST /v1/messages/count_tokens with a cheap
// characters-over-three estimate; real tokenization is left to providers.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	tokens := (len(body) + 2) / 3
	if tokens < 1 {
		tokens = 1
	}
	w.Header().Add("Warning", `299 llm-proxy "token count is a conservative estimate"`)
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": tokens})
}

// countErroredToolResults reads only the latest turn, so replaying an
// earlier tool failure cannot charge it twice.
func countErroredToolResults(message []byte) int {
	var msg struct {
		Content []struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
		} `json:"content"`
	}
	if json.Unmarshal(message, &msg) != nil {
		return 0
	}
	n := 0
	for _, block := range msg.Content {
		if block.Type == "tool_result" && block.IsError {
			n++
		}
	}
	return n
}
