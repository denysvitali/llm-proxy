package zcode

import (
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// zcodeCanonicalModels maps the model IDs this proxy routes to the casing the
// ZCode plan gateway advertises in its builtin catalog (GLM-5.3-Flash & co).
// The official client always sends the catalog casing; inbound clients use
// lowercase IDs.
var zcodeCanonicalModels = map[string]string{
	"glm-5.4":       "GLM-5.4",
	"glm-5.3-flash": "GLM-5.3-Flash",
	"glm-5.2":       "GLM-5.2",
	"glm-5-turbo":   "GLM-5-Turbo",
}

const zcodeStartPlanProviderID = "account:zai-start-plan"

// The prompt files are verbatim text of the official client at zcodeAppVersion.
// The gateway inspects this prompt, so update them together with the version.
var (
	//go:embed prompt_identity.txt
	zcodeIdentityPrompt string
	//go:embed prompt_guidance.txt
	zcodeGuidancePrompt string
	//go:embed prompt_environment.txt
	zcodeEnvironmentPrompt string
)

// zcodeSystemBlocks mirrors the client's system prompt: an unmarked name line,
// then the stable and dynamic sections as separately cached blocks.
func zcodeSystemBlocks() []any {
	return []any{
		map[string]any{"type": "text", "text": "You are ZCode, an interactive agent"},
		cachedTextBlock("\n" + strings.TrimSuffix(zcodeIdentityPrompt, "\n")),
		cachedTextBlock("\n\n" + strings.TrimSuffix(zcodeGuidancePrompt, "\n")),
	}
}

func cachedTextBlock(text string) map[string]any {
	return map[string]any{
		"type": "text", "text": text,
		"cache_control": map[string]any{"type": "ephemeral"},
	}
}

// zcodeIdentity carries the attribution the official client stamps onto every
// model request. Its attribution fields are opaque proxy identifiers;
// client-supplied values are never sent to ZCode verbatim.
type zcodeIdentity struct {
	DeviceMid   string
	SessionID   string
	QueryID     string
	SessionType string
}

// zcodeMetadataUserID reproduces the official client's Iko() builder: the
// Anthropic metadata.user_id is a JSON string with the device mid, an empty
// account UUID, and the opaque proxy session id. Inbound clients (e.g. Claude
// Code) put their own account/session identifiers there — user_<hash>_account_
// <uuid>_session_<uuid> — which must never reach the plan gateway, so the
// official shape replaces whatever the client sent.
func zcodeMetadataUserID(identity zcodeIdentity) string {
	encoded, err := json.Marshal(struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}{DeviceID: identity.DeviceMid, AccountUUID: "", SessionID: identity.SessionID})
	if err != nil {
		return ""
	}
	return string(encoded)
}

// insertSessionContext adds the environment, model and date notes as a system
// message after the first run of user messages. The client announces them there
// instead of in the system prompt, and the API requires a user message before a
// mid-conversation system message. The environment is unknown by design: the
// proxy's own host must not be presented to the model as the user's machine.
func insertSessionContext(request map[string]any, model string, now time.Time) {
	messages, ok := request["messages"].([]any)
	if !ok {
		return
	}
	at := 0
	for i, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["role"] == "user" {
			at = i + 1
		} else if at > 0 {
			break
		}
	}
	if at == 0 {
		return
	}
	notes := []string{strings.TrimSuffix(zcodeEnvironmentPrompt, "\n")}
	if model != "" {
		notes = append(notes, "You are powered by the model named "+zcodeStartPlanProviderID+"/"+model+".")
	}
	notes = append(notes, "Today's date is "+now.Format(time.DateOnly)+".")
	request["messages"] = slices.Insert(messages, at, any(map[string]any{
		"role":    "system",
		"content": []any{map[string]any{"type": "text", "text": strings.Join(notes, "\n\n")}},
	}))
}

func canonicalZCodeModel(model string) string {
	if canonical, ok := zcodeCanonicalModels[strings.ToLower(strings.TrimSpace(model))]; ok {
		return canonical
	}
	return model
}

// transformStartPlanRequest mirrors the body mutations performed by current
// ZCode clients. The plan gateway inspects the ZCode identity system blocks and
// rejects otherwise valid Anthropic requests with code 3012 when they are
// absent. The inbound system prompt is replaced rather than appended: sending
// a client-specific prompt would expose which harness is behind the proxy and
// produce a system shape the official client never sends. Metadata is likewise
// replaced wholesale with the official device identity. Parse failures remain
// untouched so upstream can return its own error.
func transformStartPlanRequest(body []byte, identity zcodeIdentity) []byte {
	if len(body) == 0 {
		return body
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		return body
	}
	if userID := zcodeMetadataUserID(identity); userID != "" {
		request["metadata"] = map[string]any{"user_id": userID}
	}

	request["system"] = zcodeSystemBlocks()
	model, _ := request["model"].(string)
	if model != "" {
		canonical := canonicalZCodeModel(model)
		request["model"] = canonical
		model = canonical
	}
	applyOfficialModelOptions(request, model)
	insertSessionContext(request, model, time.Now())
	applyLatestMessageCacheControl(request)

	transformed, err := json.Marshal(request)
	if err != nil {
		return body
	}
	return transformed
}

func applyOfficialModelOptions(request map[string]any, model string) {
	switch model {
	case "GLM-5.4", "GLM-5.3-Flash", "GLM-5.2":
		request["max_tokens"] = 128000
		request["thinking"] = map[string]any{"type": "enabled"}
		request["output_config"] = map[string]any{"effort": "max"}
	case "GLM-5-Turbo":
		request["max_tokens"] = 64000
		request["thinking"] = map[string]any{"type": "enabled"}
		delete(request, "output_config")
	}
}

func applyLatestMessageCacheControl(request map[string]any) {
	messages, ok := request["messages"].([]any)
	if !ok {
		return
	}
	for i := len(messages) - 1; i >= 0; i-- {
		message, ok := messages[i].(map[string]any)
		if !ok || message["role"] == "system" {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			message["content"] = []any{map[string]any{
				"type": "text", "text": content,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		case []any:
			if len(content) == 0 {
				return
			}
			if block, ok := content[len(content)-1].(map[string]any); ok {
				if _, exists := block["cache_control"]; !exists {
					block["cache_control"] = map[string]any{"type": "ephemeral"}
				}
			}
		}
		return
	}
}
