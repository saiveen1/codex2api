package proxy

// ASB 通道的工具映射：Responses tools <-> Cloud dynamicTools。
//
// Cloud 线程自带同名工具（exec_command / apply_patch / shell…），客户端撞名会被
// 云端抢走并在无沙箱线程里报错，所以撞名一律加 client_ 前缀，回填时再还原。

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/codex2api/security"
	"github.com/tidwall/gjson"
)

// cloudBuiltinToolNames 是 Cloud aeon_child 线程自带、会抢占同名客户端工具的工具名。
var cloudBuiltinToolNames = map[string]bool{
	"exec_command": true, "write_stdin": true, "apply_patch": true, "view_image": true,
	"list_mcp_resources": true, "list_mcp_resource_templates": true, "read_mcp_resource": true,
	"wait_for_environment": true, "exec": true, "wait": true, "shell": true,
	"shell_command": true, "local_shell": true, "update_plan": true,
	"request_user_input": true, "send_input": true, "close_agent": true, "resume_agent": true,
	"spawn_agent": true, "send_message": true, "wait_agent": true, "list_agents": true,
	"interrupt_agent": true, "followup_task": true,
	"clock__curr_time": true, "image_gen__imagegen": true, "message_user__request_user_input": true,
	"request_user_input_async": true, "send_message_to_user_async": true,
}

const aeonClientToolPrefix = "client_"

// Codex's native exec grammar accepts nonempty source, optionally preceded by
// an @exec pragma. Match only this grammar; arbitrary Lark is not supported.
const aeonExecSourceGrammar = `start: pragma_source | plain_source
pragma_source: PRAGMA_LINE NEWLINE SOURCE
plain_source: SOURCE

PRAGMA_LINE: /[ \t]*\/\/ @exec:[^\r\n]*/
NEWLINE: /\r?\n/
SOURCE: /[\s\S]+/`

type aeonSerialCallsKey struct{}

type aeonToolKind struct {
	nonemptySource               bool
	name, namespace              string
	custom, additional, disabled bool
	schema                       aeonDigest
	strict                       *aeonStrictSchema
}

// Registration and decoding share this table; never resolve a missing scoped
// tool by falling back to an unrelated top-level tool with the same name.
type aeonToolPlan struct {
	values          []any
	kinds           map[string]aeonToolKind
	topWire, names  map[string]bool
	count           int
	hasAdditional   bool
	hasHostedSearch bool
}

func aeonToolKey(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "\x00" + name
}

// The client transcript uses the original names. Terra also sees cloud tools
// with those names, so give it the actual registered aliases for this turn.
func aeonClientToolRouting(kinds map[string]aeonToolKind) string {
	active := false
	aliases := make(map[string]string)
	for wire, kind := range kinds {
		if kind.disabled {
			continue
		}
		active = true
		if ns, _, scoped := strings.Cut(wire, "\x00"); scoped {
			if kind.namespace == "functions" || kind.namespace == "collaboration" {
				aliases[kind.namespace] = ns
				if kind.namespace == "functions" && kind.name == "exec" && kind.nonemptySource {
					aliases["functions.exec"] = ns + ".exec (send JavaScript in the input field to call the client's tools)"
				}
			}
		} else if cloudBuiltinToolNames[kind.name] {
			aliases[kind.name] = wire
		}
	}
	if !active {
		return ""
	}
	lines := []string{"Workspace tools are provided by the connected client and execute with its permissions. For workspace operations, call the registered dynamic tools and use their returned results. These tools work independently of any cloud execution environment. For wrapped custom tools, put the complete raw input in the input string field."}
	var mappings []string
	for original, registered := range aliases {
		mappings = append(mappings, original+" -> "+registered)
	}
	sort.Strings(mappings)
	if len(mappings) > 0 {
		lines = append(lines, "Use these registered names for the corresponding client tools or namespaces:", strings.Join(mappings, "\n"))
	}
	return strings.Join(lines, "\n")
}

func aeonToolName(v gjson.Result) bool {
	s := v.String()
	return v.Type == gjson.String && s != "" && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsRune(s, '\x00')
}

func (p *aeonToolPlan) wire(base string) string {
	name := base
	for i := 2; p.topWire[name]; i++ {
		name = fmt.Sprintf("%s_%d", base, i)
	}
	p.topWire[name] = true
	return name
}

func aeonOnlyFields(obj gjson.Result, allowed ...string) bool {
	if !obj.IsObject() {
		return false
	}
	ok := true
	obj.ForEach(func(k, _ gjson.Result) bool {
		for _, field := range allowed {
			if k.String() == field {
				return true
			}
		}
		ok = false
		return false
	})
	return ok
}

func (p *aeonToolPlan) leaf(t gjson.Result, ns, wireNS string) (any, error) {
	typ := t.Get("type").String()
	spec := t
	if inner := t.Get("function"); inner.Exists() {
		if typ != "function" || !aeonOnlyFields(t, "type", "function", "defer_loading") || !inner.IsObject() {
			return nil, fmt.Errorf("ambiguous ASB function declaration")
		}
		spec = inner
	}
	if !aeonOnlyFields(spec, "type", "name", "description", "parameters", "input_schema", "strict", "format", "defer_loading") {
		return nil, fmt.Errorf("unsupported ASB tool declaration field")
	}
	name := spec.Get("name").String()
	schema := spec.Get("parameters")
	desc := spec.Get("description")
	custom := typ == "custom"
	if desc.Exists() && desc.Type != gjson.String {
		return nil, fmt.Errorf("ASB tool description must be text")
	}
	if s := spec.Get("input_schema"); s.Exists() {
		if schema.Exists() {
			return nil, fmt.Errorf("ambiguous ASB tool schema")
		}
		schema = s
	}
	if schema.Exists() && !schema.IsObject() {
		return nil, fmt.Errorf("invalid ASB tool schema")
	}
	var inputSchema any = map[string]any{"type": "object", "properties": map[string]any{}}
	if schema.Exists() {
		inputSchema = json.RawMessage(schema.Raw)
	}
	switch typ {
	case "function", "custom", "":
		if !aeonToolName(spec.Get("name")) {
			return nil, fmt.Errorf("invalid ASB tool name")
		}
	case "local_shell":
		if spec.Get("name").Exists() {
			return nil, fmt.Errorf("ASB local_shell expects an unnamed declaration")
		}
		name = "local_shell"
		if !schema.Exists() {
			inputSchema = json.RawMessage(`{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}},"workdir":{"type":"string"},"timeout_ms":{"type":"number"}}}`)
		}
	default:
		return nil, fmt.Errorf("unsupported ASB tool type: %.64s", typ)
	}
	strict, err := aeonUniqueFileField(spec, "strict")
	if err != nil || strict.Type != gjson.False && strict.Type != gjson.True && strict.Type != gjson.Null {
		return nil, fmt.Errorf("invalid ASB strict flag")
	}
	var strictSchema *aeonStrictSchema
	if strict.Type == gjson.True {
		if typ != "function" && typ != "" {
			return nil, fmt.Errorf("ASB can enforce strict schemas only for function tools")
		}
		strictSchema, err = aeonCompileStrict(schema)
		if err != nil {
			return nil, err
		}
	}
	format := spec.Get("format")
	nonempty := custom && aeonOnlyFields(format, "type", "syntax", "definition") && format.Get("type").Str == "grammar" && format.Get("syntax").Str == "lark" && strings.TrimSpace(strings.ReplaceAll(format.Get("definition").Str, "\r\n", "\n")) == aeonExecSourceGrammar
	if format.Exists() && !nonempty && (!custom || !aeonOnlyFields(format, "type") || format.Get("type").String() != "text") {
		return nil, fmt.Errorf("unsupported ASB custom tool grammar or format")
	}
	description := desc.String()
	if custom {
		if schema.Exists() {
			return nil, fmt.Errorf("ASB custom tools cannot specify a JSON schema")
		}
		inputSchema = map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}, "required": []string{"input"}}
		description = strings.TrimSpace(description + "\n\nPut the complete raw tool input in the \"input\" string field.")
	}
	key := aeonToolKey(ns, name)
	if p.names[key] {
		return nil, fmt.Errorf("duplicate ASB tool in the same namespace")
	}
	p.names[key] = true
	wire := name
	if ns == "" {
		if cloudBuiltinToolNames[name] {
			wire = aeonClientToolPrefix + name
		}
		wire = p.wire(wire)
	}
	p.count++
	if p.count > 128 {
		return nil, fmt.Errorf("too many ASB tools")
	}
	schemaJSON, err := json.Marshal(inputSchema)
	if err != nil {
		return nil, err
	}
	p.kinds[strings.Clone(aeonToolKey(wireNS, wire))] = aeonToolKind{name: strings.Clone(name), namespace: strings.Clone(ns), custom: custom, strict: strictSchema, nonemptySource: nonempty, schema: aeonDigestJSON(string(schemaJSON), false), additional: p.hasAdditional}
	fn := map[string]any{"name": wire, "inputSchema": inputSchema}
	if description != "" {
		fn["description"] = description
	}
	for _, v := range []gjson.Result{t.Get("defer_loading"), spec.Get("defer_loading")} {
		if v.Exists() && v.Type != gjson.False && v.Type != gjson.True {
			return nil, fmt.Errorf("invalid ASB defer_loading flag")
		}
		if v.Bool() {
			fn["deferLoading"] = true
		}
	}
	return map[string]any{"function": fn}, nil
}

func (p *aeonToolPlan) add(t gjson.Result) error {
	children := t.Get("tools")
	if !children.Exists() {
		v, err := p.leaf(t, "", "")
		if err != nil {
			return err
		}
		p.values = append(p.values, v)
		return nil
	}
	typ := t.Get("type").String()
	if typ != "" && typ != "namespace" && typ != "additional_tools" || !aeonOnlyFields(t, "type", "name", "description", "tools") || !children.IsArray() || children.Get("#").Int() == 0 || children.Get("#").Int() > 128 {
		return fmt.Errorf("invalid ASB namespace declaration")
	}
	n := t.Get("name")
	ns := n.String()
	wireNS := ns
	if n.Exists() && n.Type != gjson.String || ns != "" && !aeonToolName(n) || typ == "namespace" && ns == "" {
		return fmt.Errorf("invalid ASB namespace name")
	}
	desc := t.Get("description")
	if desc.Exists() && (desc.Type != gjson.String || ns == "" && desc.String() != "") {
		return fmt.Errorf("invalid ASB namespace description")
	}
	if ns != "" {
		// Namespace and top-level functions share a wire name allocator, but
		// not a client identity (a client can declare both with the same name).
		key := "\x00" + ns
		if p.names[key] {
			return fmt.Errorf("duplicate ASB namespace")
		}
		p.names[key] = true
		if ns == "functions" || ns == "collaboration" {
			wireNS = aeonClientToolPrefix + ns
		}
		wireNS = p.wire(wireNS)
	}
	var members []any
	for _, child := range children.Array() {
		if ns == "" {
			if child.Get("tools").Exists() {
				return fmt.Errorf("nested ASB tool groups are not supported")
			}
		}
		v, err := p.leaf(child, ns, wireNS)
		if err != nil {
			return err
		}
		members = append(members, v)
	}
	if ns == "" {
		p.values = append(p.values, members...)
	} else {
		p.values = append(p.values, map[string]any{"namespace": map[string]any{"name": wireNS, "description": desc.String(), "tools": map[string]any{"values": members}}})
	}
	return nil
}

func aeonHostedSearchType(typ string) bool {
	return typ == "web_search" || typ == "web_search_preview"
}

func aeonSearchStrings(v gjson.Result) bool {
	if !v.IsArray() {
		return false
	}
	for _, item := range v.Array() {
		if item.Type != gjson.String {
			return false
		}
	}
	return true
}

// Recognize only pure hosted declarations. Their configuration is never sent
// to Cloud (including location and domain filters), nor registered as a tool.
func aeonHostedSearchDeclaration(tool gjson.Result) bool {
	seen := make(map[string]bool, 7)
	valid := true
	tool.ForEach(func(k, v gjson.Result) bool {
		key := k.String()
		if seen[key] {
			valid = false
			return false
		}
		seen[key] = true
		switch key {
		case "type":
			valid = v.Type == gjson.String && aeonHostedSearchType(v.String())
		case "external_web_access", "indexed_web_access":
			valid = v.Type == gjson.Null || v.Type == gjson.True || v.Type == gjson.False
		case "search_context_size":
			valid = v.Type == gjson.Null || v.Type == gjson.String && (v.Str == "low" || v.Str == "medium" || v.Str == "high")
		case "search_content_types":
			valid = v.Type == gjson.Null || aeonSearchStrings(v)
		case "filters":
			valid = v.Type == gjson.Null || aeonOnlyFields(v, "allowed_domains", "blocked_domains")
			if valid && v.IsObject() {
				v.ForEach(func(_, field gjson.Result) bool {
					valid = field.Type == gjson.Null || aeonSearchStrings(field)
					return valid
				})
			}
		case "user_location":
			valid = v.Type == gjson.Null || aeonOnlyFields(v, "type", "country", "region", "city", "timezone")
			if valid && v.IsObject() {
				v.ForEach(func(_, field gjson.Result) bool {
					valid = field.Type == gjson.Null || field.Type == gjson.String
					return valid
				})
			}
		default:
			valid = false
		}
		return valid
	})
	return valid && seen["type"]
}

func (p *aeonToolPlan) addList(list gjson.Result, topLevel bool) error {
	if !list.IsArray() || list.Get("#").Int() > 128 {
		return fmt.Errorf("invalid or oversized ASB tool list")
	}
	for _, item := range list.Array() {
		if topLevel && aeonHostedSearchType(item.Get("type").String()) {
			if !aeonHostedSearchDeclaration(item) {
				return fmt.Errorf("unsupported ASB hosted web search declaration")
			}
			p.hasHostedSearch = true
			continue
		}
		if err := p.add(item); err != nil {
			return err
		}
	}
	return nil
}

func (p *aeonToolPlan) additional(t gjson.Result) error {
	// Reject mixed declarations/data rather than silently dropping a message,
	// media attachment or another declaration when stripping this item.
	if t.Get("tools").Exists() {
		if !t.Get("name").Exists() && !t.Get("description").Exists() && aeonOnlyFields(t, "type", "id", "role", "tools") {
			for _, field := range []string{"id", "role", "tools", "type"} {
				if _, err := aeonUniqueFileField(t, field); err != nil {
					return err
				}
			}
			if id := t.Get("id"); id.Exists() && (id.Type != gjson.String || id.Str == "" || len(id.Str) > 256) {
				return fmt.Errorf("invalid additional_tools id")
			}
			if role := t.Get("role"); role.Exists() && (role.Type != gjson.String || role.Str != "developer") {
				return fmt.Errorf("invalid additional_tools role")
			}
			return p.addList(t.Get("tools"), false)
		}
		if !aeonOnlyFields(t, "type", "tools", "name", "description") {
			return fmt.Errorf("mixed additional_tools declaration")
		}
		return p.add(t)
	}
	for _, key := range []string{"value", "namespace", "tool"} {
		v := t.Get(key)
		if !v.Exists() {
			continue
		}
		if !aeonOnlyFields(t, "type", key) {
			return fmt.Errorf("mixed additional_tools declaration")
		}
		if key == "value" && v.IsArray() {
			return p.addList(v, false)
		}
		if key == "value" && aeonOnlyFields(v, "tools") && v.Get("tools").IsArray() {
			return p.addList(v.Get("tools"), false)
		}
		if !v.IsObject() || key == "namespace" && (!v.Get("tools").IsArray() || !aeonToolName(v.Get("name"))) {
			return fmt.Errorf("invalid additional_tools declaration")
		}
		return p.add(v)
	}
	return fmt.Errorf("missing additional_tools declaration")
}

func aeonPlanTools(body []byte) (*aeonToolPlan, error) {
	if len(body) > security.MaxRequestBodySize {
		return nil, fmt.Errorf("oversized ASB request")
	}
	root := jsonbody.View(body)
	if root.Get("additional_tools").Exists() {
		return nil, fmt.Errorf("ASB additional_tools must be an input item")
	}
	for _, field := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
		if _, err := aeonUniqueFileField(root, field); err != nil {
			return nil, fmt.Errorf("duplicate ASB tool parameter: %s", field)
		}
	}
	p := &aeonToolPlan{kinds: map[string]aeonToolKind{}, names: map[string]bool{}, topWire: map[string]bool{}}
	tools := root.Get("tools")
	size := len(tools.Raw)
	if size > 256<<10 {
		return nil, fmt.Errorf("oversized ASB tools declaration")
	}
	if tools.Type != gjson.Null {
		// The plan escapes this call; own only the bounded declaration, not
		// the full request backing the read-only view.
		if err := p.addList(gjson.Parse(strings.Clone(tools.Raw)), true); err != nil {
			return nil, err
		}
	}
	var err error
	if input := root.Get("input"); input.IsArray() {
		input.ForEach(func(_, it gjson.Result) bool {
			if it.Get("type").String() == "additional_tools" {
				size += len(it.Raw)
				if size > 256<<10 {
					err = fmt.Errorf("oversized ASB tools declaration")
					return false
				}
				p.hasAdditional = true
				err = p.additional(gjson.Parse(strings.Clone(it.Raw)))
			}
			return err == nil
		})
	}
	if err != nil {
		return nil, err
	}
	if choice := root.Get("tool_choice"); choice.Type != gjson.Null {
		switch {
		case choice.Type == gjson.String && choice.Str == "auto":
		case choice.Type == gjson.String && choice.Str == "none" && p.count == 0:
		case p.hasHostedSearch || aeonHostedSearchType(choice.String()) || aeonHostedSearchType(choice.Get("type").String()):
			return nil, fmt.Errorf("ASB does not provide hosted web search and supports only auto tool_choice with tools")
		default:
			return nil, fmt.Errorf("ASB supports only auto tool_choice with tools; none requires no client tools")
		}
	}
	if v := root.Get("parallel_tool_calls"); v.Type != gjson.Null && v.Type != gjson.True && v.Type != gjson.False {
		return nil, fmt.Errorf("ASB parallel_tool_calls must be boolean")
	}
	return p, nil
}

func validateAeonToolRequest(body []byte) error { _, err := aeonPlanTools(body); return err }

// Strip only validated, pure declaration items, and only for AddUserMessage.
// The original request (including declarations) is still used for history hashes.
func (p *aeonToolPlan) inputBody(body []byte) ([]byte, error) {
	if !p.hasAdditional {
		return body, nil
	}
	input := jsonbody.GetView(body, "input")
	// Keep unrelated item bytes verbatim and build only the resulting body.
	out := make([]byte, 0, len(body))
	out = append(out, body[:input.Index]...)
	out = append(out, '[')
	first := true
	err := aeonEachInput(input, "input item", func(it gjson.Result) error {
		if it.Get("type").String() != "additional_tools" {
			if !first {
				out = append(out, ',')
			}
			out = append(out, it.Raw...)
			first = false
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out = append(out, ']')
	return append(out, body[input.Index+len(input.Raw):]...), nil
}

func aeonDynamicTools(body []byte) []any {
	p, err := aeonPlanTools(body)
	if err != nil {
		return nil
	}
	return p.values
}
func aeonRestoreToolName(wire string, body []byte) string {
	p, err := aeonPlanTools(body)
	if err == nil {
		if k, ok := p.kinds[wire]; ok {
			return k.name
		}
	}
	return wire
}

// aeonToolCallItem 是 Cloud itemToolCall 归一化后的工具调用。
type aeonToolCallItem struct {
	CallID    string
	Name      string
	Namespace string
	Arguments string
	RequestID string
	Custom    bool
}

// aeonParseToolCall 解析 ServerRequest 里的 itemToolCall。
func aeonParseToolCall(tc gjson.Result, kinds map[string]aeonToolKind) (aeonToolCallItem, bool) {
	p := tc.Get("params")
	reqID := aeonRequestID(tc.Get("id"))
	ns := p.Get("namespace")
	name := p.Get("tool")
	if name.Type != gjson.String || strings.ContainsRune(name.String(), '\x00') || ns.Exists() && ns.Type != gjson.Null && (ns.Type != gjson.String || strings.ContainsRune(ns.String(), '\x00')) {
		return aeonToolCallItem{}, false
	}
	kind, ok := kinds[aeonToolKey(ns.String(), name.String())]
	if !ok || kind.disabled || reqID == "" || len(reqID) > 256 {
		return aeonToolCallItem{}, false
	}
	args := "{}"
	if raw := p.Get("arguments"); raw.Exists() {
		args = raw.String()
		if !gjson.Valid(args) || !gjson.Parse(args).IsObject() {
			return aeonToolCallItem{}, false
		}
	}
	if kind.strict != nil && !kind.strict.matches(args) {
		// Never expose an executable call whose arguments violate the promised schema.
		return aeonToolCallItem{}, false
	}
	if kind.custom {
		wrapped := gjson.Parse(args)
		if wrapped.Get("input").Type != gjson.String || len(wrapped.Map()) != 1 {
			return aeonToolCallItem{}, false
		}
		args = wrapped.Get("input").String()
		if kind.nonemptySource && args == "" {
			return aeonToolCallItem{}, false
		}
	}
	return aeonToolCallItem{RequestID: strings.Clone(reqID), CallID: "call_aeon_" + randomAeonID(), Name: kind.name, Namespace: kind.namespace, Arguments: args, Custom: kind.custom}, true
}

// aeonRequestID 取 serverRequest id（字符串或 {string|integer}）。
func aeonRequestID(id gjson.Result) string {
	if id.Type == gjson.String {
		return strings.TrimSpace(id.String())
	}
	if v := id.Get("string"); v.Type == gjson.String {
		return v.String()
	}
	if v := id.Get("integer"); v.Type == gjson.Number {
		return v.Raw
	} else if v.Type == gjson.String {
		return v.String()
	}
	return ""
}
