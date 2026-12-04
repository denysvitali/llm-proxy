package server

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// handleMessages serves POST /v1/messages (Anthropic Messages API). Requests
// are forwarded natively when the routed backend speaks Anthropic, otherwise
// they are translated to the best wire format the backend supports and the
// response is translated back so clients always see pure Anthropic.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}

	envelope, err := decodeOpenAIEnvelope(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if err := translate.ValidateGenerationControls(body, string(backend.KindAnthropic)); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if err := translate.ValidateMessageInput(body, string(backend.KindAnthropic)); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	chain, ok := s.resolveChain(r.Context(), envelope.Model)
	if !ok {
		writeAnthropicError(w, http.StatusNotFound, "not_found_error",
			fmt.Sprintf("model %q has no available backend", envelope.Model))
		return
	}

	// Errored tool results arrive one turn after the call they answer;
	// counting them here is what makes the tool-call error rate meaningful.
	s.recordInboundToolErrors(body, chain[0].backend.Name(), chain[0].model)

	log := s.log.WithFields(logrus.Fields{
		"request_id": RequestID(r.Context()),
		"model":      envelope.Model,
		"backend":    chain[0].backend.Name(),
	})

	env := translateEnv{
		kind:        backend.KindAnthropic,
		body:        body,
		clientModel: envelope.Model,
		streaming:   envelope.Stream,
	}
	s.exchangeChain(w, r, log, chain, anthropicDialect(), env)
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

// recordInboundToolErrors attributes errored tool results carried by an
// inbound request body to the resolved backend/model. This is what makes the
// tool-call error rate meaningful: the error surfaces one turn after the
// tool call itself. Only blocks in the LAST message are counted: agent loops
// replay the full history each turn, so earlier messages are re-sends whose
// errors were already counted on the turn they first appeared. Counting the
// whole body would multiply one real error by the number of subsequent turns
// (3 errors replayed over 10 turns → a "3000%" error rate).
func (s *Server) recordInboundToolErrors(body []byte, backendName, model string) {
	if n := countErroredToolResults(body, true); n > 0 {
		s.stats.RecordToolErrors(backendName, model, int64(n))
	}
}

// countErroredToolResults counts Anthropic tool_result blocks flagged
// is_error in an inbound request body. Only Anthropic-shaped requests carry
// an explicit error flag; OpenAI tool results are plain content. With
// lastMessageOnly, only the final message is scanned — inbound agent-loop
// requests replay prior turns, so scanning everything would recount errors
// that already surfaced.
func countErroredToolResults(body []byte, lastMessageOnly bool) int {
	var probe struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return 0
	}
	messages := probe.Messages
	if lastMessageOnly && len(messages) > 0 {
		messages = messages[len(messages)-1:]
	}
	n := 0
	for _, msg := range messages {
		var blocks []struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue // string content carries no tool results
		}
		for _, b := range blocks {
			if b.Type == "tool_result" && b.IsError {
				n++
			}
		}
	}
	return n
}
