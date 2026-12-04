package translate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// responseNamespaceTool records the exact client identity behind a flat wire
// name, including top-level tools that would otherwise collide with namespaces.
type responseNamespaceTool struct {
	Qualified string
	Namespace string
	Name      string
}

// responsesTools assigns deterministic, collision-free names. Every request and
// response path uses this same map; unqualified response names are never guessed.
func responsesTools(body []byte) ([]responsesFunctionTool, map[string]responseNamespaceTool, error) {
	var envelope struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, nil, err
	}
	collector := responsesToolCollector{seen: make(map[[2]string]bool), preferred: make(map[string]int)}
	for _, raw := range envelope.Tools {
		if err := collector.addTopLevel(raw); err != nil {
			return nil, nil, err
		}
	}
	mapped := collector.assignFlatNames()
	return collector.tools, mapped, nil
}

// responsesToolCollector gathers function tools in request order with the
// client identity (namespace, name) behind each one.
type responsesToolCollector struct {
	tools      []responsesFunctionTool
	identities []responseNamespaceTool
	seen       map[[2]string]bool
	// preferred counts how many identities want each qualified name.
	preferred map[string]int
}

// addTopLevel records one entry of the request's tools array, expanding a
// namespace into its nested function tools.
func (c *responsesToolCollector) addTopLevel(raw json.RawMessage) error {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return fmt.Errorf("decode tool: %w", err)
	}
	if header.Type != "namespace" {
		return c.add(raw, "")
	}
	name, tools, err := decodeResponsesNamespace(raw)
	if err != nil {
		return err
	}
	for _, raw := range tools {
		if err := c.add(raw, name); err != nil {
			return err
		}
	}
	return nil
}

// decodeResponsesNamespace returns a namespace's name and nested tools. The
// envelope is decoded leniently: Codex annotates it with description and
// strict, which the flat wires cannot carry but the nested function surface
// is unaffected by dropping them.
func decodeResponsesNamespace(raw json.RawMessage) (string, []json.RawMessage, error) {
	invalid := fmt.Errorf("namespace requires name and non-empty tools")
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields["name"] == nil || len(fields["tools"]) == 0 {
		return "", nil, invalid
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil {
		return "", nil, invalid
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(fields["tools"], &tools); err != nil || len(tools) == 0 {
		return "", nil, invalid
	}
	return name, tools, nil
}

// add records one function tool. A tool with no function representation is
// skipped: the exchange can proceed without it.
func (c *responsesToolCollector) add(raw json.RawMessage, namespace string) error {
	tool, err := decodeResponsesFunctionTool(raw)
	if err != nil {
		return err
	}
	if tool.Type != "function" || tool.Name == "" {
		// Web search and other client-executed capabilities cannot be served
		// from the target wire; dropping the tool beats failing the turn.
		return nil
	}
	identity := [2]string{namespace, tool.Name}
	if c.seen[identity] {
		return fmt.Errorf("duplicate tool identity %q in namespace %q", tool.Name, namespace)
	}
	c.seen[identity] = true
	name := tool.Name
	if namespace != "" {
		name = qualifyResponsesToolName(namespace, name)
	}
	c.preferred[name]++
	c.identities = append(c.identities, responseNamespaceTool{Qualified: name, Namespace: namespace, Name: tool.Name})
	c.tools = append(c.tools, tool)
	return nil
}

// decodeResponsesFunctionTool decodes a function tool, tolerating client-side
// extras (Codex's multi_agent tool carries a "tools" array): unknown fields
// are stripped and the decode retried — the function surface is unchanged.
func decodeResponsesFunctionTool(raw json.RawMessage) (responsesFunctionTool, error) {
	var tool responsesFunctionTool
	if err := decodeContentPart(raw, &tool); err == nil {
		return tool, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return tool, fmt.Errorf("unsupported function tool fields: %w", err)
	}
	for name := range fields {
		switch name {
		case "type", "name", "description", "parameters", "strict":
		default:
			delete(fields, name)
		}
	}
	if err := decodeContentPart(mustMarshal(fields), &tool); err != nil {
		return tool, fmt.Errorf("unsupported function tool fields: %w", err)
	}
	return tool, nil
}

// assignFlatNames gives every tool its wire name: the qualified name when it
// is unique and valid on flat wires, otherwise a salted digest of its identity
// that collides with no other tool's name.
func (c *responsesToolCollector) assignFlatNames() map[string]responseNamespaceTool {
	mapped := make(map[string]responseNamespaceTool, len(c.tools))
	for i, identity := range c.identities {
		name := identity.Qualified
		if c.preferred[name] != 1 || !validFlatToolName(name) {
			name = c.digestToolName(identity, mapped)
		}
		identity.Qualified = name
		mapped[name] = identity
		c.tools[i].Name = name
	}
	return mapped
}

func (c *responsesToolCollector) digestToolName(identity responseNamespaceTool, mapped map[string]responseNamespaceTool) string {
	for salt := 0; ; salt++ {
		digest := sha256.Sum256(mustMarshal([]any{identity.Namespace, identity.Name, salt}))
		name := fmt.Sprintf("llmp_tool_%x", digest[:16])
		if _, exists := mapped[name]; !exists && c.preferred[name] == 0 {
			return name
		}
	}
}

func validFlatToolName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func qualifyResponsesToolName(namespace, name string) string {
	if strings.HasSuffix(namespace, "__") {
		return namespace + name
	}
	return namespace + "__" + name
}

func responseNamespaceMap(body []byte) (map[string]responseNamespaceTool, error) {
	_, identities, err := responsesTools(body)
	return identities, err
}

func responsesWireToolName(name, namespace string, identities map[string]responseNamespaceTool) (string, error) {
	for wire, identity := range identities {
		if identity.Name == name && identity.Namespace == namespace {
			return wire, nil
		}
	}
	// Historical top-level calls need not still be offered as tools, but may not
	// impersonate an alias assigned to a different identity in this request.
	if namespace == "" && name != "" {
		if _, collision := identities[name]; !collision {
			return name, nil
		}
	}
	return "", fmt.Errorf("tool %q in namespace %q has no unambiguous declaration", name, namespace)
}

func responsesWireToolChoice(choice any, identities map[string]responseNamespaceTool) (any, error) {
	value, ok := choice.(map[string]any)
	if !ok {
		return choice, nil
	}
	name, _ := value["name"].(string)
	namespace, _ := value["namespace"].(string)
	wire, err := responsesWireToolName(name, namespace, identities)
	if err != nil {
		return nil, err
	}
	return map[string]any{"type": "function", "name": wire}, nil
}

func restoreResponsesToolName(name string, identities map[string]responseNamespaceTool) (string, string) {
	if tool, ok := identities[name]; ok {
		return tool.Name, tool.Namespace
	}
	return name, ""
}
