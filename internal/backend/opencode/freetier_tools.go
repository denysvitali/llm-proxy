package opencode

import (
	_ "embed"
	"encoding/json"
	"slices"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

// freeTierTools is the OpenCode tool signature Zen's free tier requires in the
// request body. Names are matched exactly (lowercase); the model is never
// asked to call the injected copies when the caller supplied tools of its
// own. The list mirrors OpenCode's built-in agent tool set; Zen rejects
// requests whose tool set does not contain all of them (extras are fine).
var freeTierTools = []string{"edit", "execute", "glob", "grep", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write"}

//go:embed freetier_tools.json
var freeTierToolsJSON string

// freeTierToolDefs holds OpenCode's full Chat Completions tool definitions,
// keyed by function name.
var freeTierToolDefs map[string]json.RawMessage

func init() {
	var tools []json.RawMessage
	if err := json.Unmarshal([]byte(freeTierToolsJSON), &tools); err != nil {
		return
	}
	freeTierToolDefs = make(map[string]json.RawMessage, len(tools))
	for _, t := range tools {
		var probe struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(t, &probe) == nil && probe.Function.Name != "" {
			freeTierToolDefs[probe.Function.Name] = t
		}
	}
}

// isOpenCodeTool reports whether name (already lowercased) is one of the
// OpenCode tool names the free tier requires.
func isOpenCodeTool(name string) bool {
	return slices.Contains(freeTierTools, name)
}

// toolName returns the name of one encoded tool definition: top-level name for
// Anthropic, function.name (falling back to name) for OpenAI shapes.
func toolName(kind backend.Kind, encoded json.RawMessage) string {
	if kind == backend.KindAnthropic {
		var tool struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(encoded, &tool) == nil {
			return tool.Name
		}
		return ""
	}
	var tool struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	if json.Unmarshal(encoded, &tool) != nil {
		return ""
	}
	if tool.Function.Name != "" {
		return tool.Function.Name
	}
	return tool.Name
}

func freeTierToolChoiceNone(kind backend.Kind) any {
	if kind == backend.KindAnthropic {
		return map[string]any{"type": "none"}
	}
	return "none"
}

// freeTierTool returns a full OpenCode tool definition when available (so
// Zen's free tier accepts fresh sessions), falling back to a minimal but
// schema-valid definition.
func freeTierTool(kind backend.Kind, name string) json.RawMessage {
	if kind == backend.KindOpenAIChat {
		if def, ok := freeTierToolDefs[name]; ok {
			return def
		}
	}
	desc, params := freeTierToolSpec(name)
	var tool map[string]any
	if kind == backend.KindAnthropic {
		tool = map[string]any{
			"name":         name,
			"description":  desc,
			"input_schema": params,
		}
	} else {
		tool = map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
				"parameters":  params,
			},
		}
	}
	encoded, err := json.Marshal(tool)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

// freeTierToolProp is one property of a fallback tool's parameter schema.
type freeTierToolProp struct {
	name, typ, description string
}

// freeTierToolSchema is a fallback tool definition: its description plus an
// object parameter schema built from props and required.
type freeTierToolSchema struct {
	description string
	props       []freeTierToolProp
	required    []string
}

var bashToolSchema = freeTierToolSchema{
	description: "Executes a given bash command in a persistent shell session with optional timeout.",
	props: []freeTierToolProp{
		{"command", "string", "The bash command to execute."},
		{"workdir", "string", "Working directory for the command."},
		{"timeout", "number", "Optional timeout in milliseconds."},
	},
	required: []string{"command"},
}

var freeTierToolSchemas = map[string]freeTierToolSchema{
	"bash":  bashToolSchema,
	"shell": bashToolSchema,
	"edit": {
		description: "Performs exact string replacements in files.",
		props: []freeTierToolProp{
			{"file_path", "string", "The absolute path to the file to modify."},
			{"old_string", "string", "The text to replace."},
			{"new_string", "string", "The text to replace it with."},
		},
		required: []string{"file_path", "old_string", "new_string"},
	},
	"glob": {
		description: "Fast file pattern matching tool that retrieves files matching a glob pattern.",
		props: []freeTierToolProp{
			{"pattern", "string", "The glob pattern to match against."},
			{"path", "string", "Directory to search in; defaults to the current workspace."},
		},
		required: []string{"pattern"},
	},
	"grep": {
		description: "Fast content search tool that matches regex patterns across files.",
		props: []freeTierToolProp{
			{"pattern", "string", "The regular expression to match."},
			{"path", "string", "Directory or file to search in."},
			{"include", "string", "File filter (e.g. *.go)."},
		},
		required: []string{"pattern"},
	},
	"question": {
		description: "Ask the user a question.",
		props:       []freeTierToolProp{{"question", "string", "The question to ask."}},
		required:    []string{"question"},
	},
	"read": {
		description: "Reads a file from the filesystem and returns its content.",
		props: []freeTierToolProp{
			{"file_path", "string", "Path to the file to read."},
			{"offset", "number", "Line number to start reading from (1-based)."},
			{"limit", "number", "Maximum number of lines to read."},
		},
		required: []string{"file_path"},
	},
	"execute": {
		description: "Executes a given command.",
		props:       []freeTierToolProp{{"command", "string", "The command to execute."}},
		required:    []string{"command"},
	},
	"write": {
		description: "Writes a file to the filesystem.",
		props: []freeTierToolProp{
			{"file_path", "string", "Path to the file to write."},
			{"content", "string", "Content to write."},
		},
		required: []string{"file_path", "content"},
	},
}

func freeTierToolSpec(name string) (description string, parameters map[string]any) {
	spec, ok := freeTierToolSchemas[name]
	if !ok {
		return "OpenCode tool.", map[string]any{"type": "object", "properties": map[string]any{}}
	}
	props := make(map[string]any, len(spec.props))
	for _, p := range spec.props {
		props[p.name] = map[string]any{"type": p.typ, "description": p.description}
	}
	return spec.description, map[string]any{
		"type":       "object",
		"properties": props,
		"required":   spec.required,
	}
}
