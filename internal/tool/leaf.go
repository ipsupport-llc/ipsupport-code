package tool

import (
	"fmt"
	"strings"
)

// The Leaf tool set: five flat tools (Read, Write, Edit, Glob, Bash) with
// plain named parameters, in place of the fat {"action", "params"} tools.
// Offered when a connection sets tool_style "leaf". Models trained in that
// harness expect these exact names, parameters and descriptions, and other
// models know the shape from elsewhere; each call is mapped onto the matching
// action of the file or run tool, so policy, approvals and risk scoring see
// the same (tool, action, params) as ever.
//
// The names, parameters and descriptions follow the Leaf harness of
// FrogNano (https://github.com/microsoft/FrogNano), Copyright (c) Microsoft
// Corporation, MIT License. Read's description leaves out "Returns numbered
// lines", which the file tool does not do.

// LeafPrompt is the system prompt of the Leaf harness, used as the base
// instruction when the Leaf tool set is on.
const LeafPrompt = "You are a software-engineering agent working in a checked-out repository.\n" +
	"Use the available tools to inspect files, make focused edits, and run commands.\n" +
	"Solve the task, validate when practical, then give a brief final answer."

type leafParam struct {
	name, typ, desc string
	required        bool
	to              string // the file/run param it becomes; "" = dropped
}

type leafTool struct {
	name, desc   string
	tool, action string
	params       []leafParam
}

var leafTools = []leafTool{
	{name: "Read", desc: "Read a text file.", tool: "file", action: "read", params: []leafParam{
		{name: "file_path", typ: "string", desc: "Path to the file to read.", required: true, to: "path"},
		{name: "offset", typ: "integer", desc: "Optional 1-based starting line.", to: "offset"},
		{name: "limit", typ: "integer", desc: "Optional maximum number of lines.", to: "limit"},
	}},
	{name: "Write", desc: "Write a complete file, creating parent directories when needed.", tool: "file", action: "write", params: []leafParam{
		{name: "file_path", typ: "string", desc: "Path to write.", required: true, to: "path"},
		{name: "content", typ: "string", desc: "Full file contents.", required: true, to: "content"},
	}},
	{name: "Edit", desc: "Replace an exact string in a text file.", tool: "file", action: "edit", params: []leafParam{
		{name: "file_path", typ: "string", desc: "Path to edit.", required: true, to: "path"},
		{name: "old_string", typ: "string", desc: "Exact text to replace.", required: true, to: "find"},
		{name: "new_string", typ: "string", desc: "Replacement text.", required: true, to: "replace"},
		{name: "replace_all", typ: "boolean", desc: "Replace every occurrence instead of requiring one match.", to: "replace_all"},
	}},
	{name: "Glob", desc: "Find files by glob pattern.", tool: "file", action: "find", params: []leafParam{
		{name: "pattern", typ: "string", desc: "Glob pattern, e.g. **/*.py.", required: true, to: "pattern"},
		{name: "path", typ: "string", desc: "Optional directory to search from.", to: "path"},
	}},
	{name: "Bash", desc: "Run a shell command in the repository workdir.", tool: "run", action: "shell", params: []leafParam{
		{name: "command", typ: "string", desc: "Command to run.", required: true, to: "command"},
		{name: "description", typ: "string", desc: "Short description of the command."},
		{name: "timeout", typ: "number", desc: "Optional timeout in seconds.", to: "timeout"},
	}},
}

func findLeaf(name string) (leafTool, bool) {
	for _, t := range leafTools {
		if t.name == name {
			return t, true
		}
	}
	return leafTool{}, false
}

// SetLeaf switches the catalog the model is offered to the Leaf tool set.
// Dispatch is unchanged: a Leaf call is translated by LeafCall first.
func (r *Registry) SetLeaf(on bool) { r.leaf = on }

// Leaf reports whether the Leaf tool set is on.
func (r *Registry) Leaf() bool { return r != nil && r.leaf }

// IsLeafName reports whether name is one of the Leaf tools this registry
// offers: a Leaf tool whose backing tool is registered.
func (r *Registry) IsLeafName(name string) bool {
	t, ok := findLeaf(name)
	return ok && r.tools[t.tool] != nil
}

// leafNames lists the Leaf tools this registry offers, in catalog order.
func (r *Registry) leafNames() []string {
	var out []string
	for _, t := range leafTools {
		if r.tools[t.tool] != nil {
			out = append(out, t.name)
		}
	}
	return out
}

// leafOpenAITools renders the Leaf tools whose backing tool is registered: a
// read-only run without commands offers no Bash.
func (r *Registry) leafOpenAITools() []map[string]any {
	var out []map[string]any
	for _, t := range leafTools {
		if r.tools[t.tool] == nil {
			continue
		}
		props := map[string]any{}
		var req []string
		for _, p := range t.params {
			props[p.name] = map[string]any{"type": p.typ, "description": p.desc}
			if p.required {
				req = append(req, p.name)
			}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.name,
				"description": t.desc,
				"parameters":  map[string]any{"type": "object", "properties": props, "required": req},
			},
		})
	}
	return out
}

// LeafCall maps a Leaf tool call onto the file or run action behind it. ok is
// false when name is not a Leaf tool this registry offers. refuse, when set,
// is the error for the model in place of running anything: a required
// parameter is missing, named as the Leaf tool names it.
func (r *Registry) LeafCall(name string, args map[string]any) (tool, action string, params map[string]any, refuse string, ok bool) {
	t, found := findLeaf(name)
	if !found || r.tools[t.tool] == nil {
		return "", "", nil, "", false
	}
	params = map[string]any{}
	var missing []string
	for _, p := range t.params {
		v, has := args[p.name]
		if p.required && (!has || v == nil) {
			missing = append(missing, p.name)
			continue
		}
		if has && p.to != "" {
			params[p.to] = v
		}
	}
	if len(missing) > 0 {
		return t.tool, t.action, params, fmt.Sprintf("%s: missing required parameter(s): %s", name, strings.Join(missing, ", ")), true
	}
	return t.tool, t.action, params, "", true
}

// UnknownLeaf is the error for a call to a tool the Leaf catalog doesn't have.
func (r *Registry) UnknownLeaf(name string) string {
	return fmt.Sprintf("unknown tool %q; available tools: %s", name, strings.Join(r.leafNames(), ", "))
}
