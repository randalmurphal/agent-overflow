package main

import (
	"fmt"
	"slices"
	"strings"
)

// modules is every generated module and what it exports. A module groups
// the values one area of the frontend reads, so a lazy surface's values do
// not join the startup bundle through a module the startup code imports.
var modules = []module{
	{
		name: "transportConstants.ts",
		doc:  "Wire vocabulary and limits the transport, pairing and refusal code shares with the Go transport, identity and app packages.",
		exports: []export{
			stringTuple("SCOPES", "Every capability name, in the spec table's order.", "internal/transport", "Scopes"),
			{
				name: "EXECUTE_SCOPES",
				doc:  "The scopes whose tier is TierExecute, in SCOPES order: what the view-only predicate is derived from.",
				from: []string{"internal/transport.Scopes", "internal/transport.scopeTiers", "internal/transport.TierExecute"},
				ts:   executeScopes,
			},
			{
				name: "AUTH_REASON_CODES",
				doc:  "Every refusal code an authentication gate can send, in ordinal order, without the empty code of an admitted request.",
				from: []string{"internal/identity.reasonCodes"},
				ts: func(p *program) (string, error) {
					codes, err := p.stringVar("internal/identity", "reasonCodes")
					if err != nil {
						return "", err
					}
					return tsTuple(tsStrings(slices.DeleteFunc(codes, func(code string) bool { return code == "" }))), nil
				},
			},
			stringConst("AUTH_PAIR_PATH", "The pairing route.", "internal/transport", "AuthPairPath"),
			stringConst("AUTH_TOKEN_PATH", "The session token route.", "internal/transport", "AuthTokenPath"),
			stringConst("AUTH_TOKEN_RECOVER_PATH", "The session token recovery route.", "internal/transport", "AuthTokenRecoverPath"),
			stringConst("AUTH_TICKET_PATH", "The WebSocket ticket route.", "internal/transport", "AuthTicketPath"),
			stringConst("AUTH_PASSKEY_BEGIN_PATH", "The passkey ceremony's first route.", "internal/transport", "AuthPasskeyBeginPath"),
			stringConst("AUTH_PASSKEY_FINISH_PATH", "The passkey ceremony's second route.", "internal/transport", "AuthPasskeyFinishPath"),
			stringConst("SESSION_CREDENTIAL_HEADER", "The header that carries a session credential.", "internal/transport", "SessionCredentialHeader"),
			stringConst("DEVICE_KEY_HEADER", "The header that carries a device's public key.", "internal/transport", "DeviceKeyHeader"),
			stringConst("REFRESH_RECOVERY_HEADER", "The header that marks a token refresh as a recovery.", "internal/transport", "RefreshRecoveryHeader"),
			stringConst("PAIRING_FRAGMENT_PREFIX", "What a minted pairing URL's fragment starts with.", "internal/app", "pairingFragmentPrefix"),
			intConst("PROTOCOL_VERSION", "The wire protocol dialect this build speaks.", "internal/transport", "ProtocolVersion"),
			intConst("SERVER_MAX_CONCURRENT_RPCS", "The calls one connection may have in flight before the server refuses the next.", "internal/transport", "DefaultMaxConcurrentRPCs"),
			intConst("PAGE_MESSAGE_LIMIT", "The characters of an RPC error's message a page shows: a remote error is shortened so its remedy fits.", "internal/app", "pageMessageLimit"),
			intConst("MAX_FRONTEND_TIMING_MS", "The longest harness timer override, in milliseconds: the longest delay setTimeout arms as given.", "internal/transport", "MaxFrontendTimingMs"),
			{
				name: "HARNESS_FRONTEND_TIMERS",
				doc:  "The harness timers the page owns: the entries of the boot's timer table that set no backend field.",
				from: []string{"internal/boot.harnessTimers"},
				ts:   frontendTimers,
			},
		},
	},
	{
		name: "dispatchRefusalConstants.ts",
		doc:  "The sentences and the legacy table of a dispatcher's refusal, as internal/dispatchrefusal declares them. Only frontend/src/lib/transport/dispatchRefusal.ts reads them.",
		exports: []export{
			stringConst("DISPATCH_REFUSAL_UNSUPPORTED", "The sentence for a call the computer it reached does not support.", "internal/dispatchrefusal", "Unsupported"),
			stringConst("DISPATCH_REFUSAL_UNREADABLE", "The sentence for a call the computer it reached could not read.", "internal/dispatchrefusal", "Unreadable"),
			{
				name: "LEGACY_DISPATCH_REFUSALS",
				doc:  "Every text a dispatcher of v0.0.14 to v0.0.19 sent before a method ran, each the whole message, with the refusal kind it means.",
				from: []string{"internal/dispatchrefusal.legacy"},
				ts:   legacyRefusals,
			},
		},
	},
	{
		name: "storeConstants.ts",
		doc:  "Stored meta keys, statuses and limits the frontend's stores read back by name from the Go store and computer packages.",
		exports: []export{
			intConst("MARK_THREADS_READ_LIMIT", "The most threads one MarkThreadsRead call may name.", "internal/store", "MarkThreadsReadLimit"),
			intTuple("IMAGE_TIER_WIDTHS", "The display widths an image derivative is made at, ascending.", "internal/attachment", "DeriveWidths"),
			stringConst("META_KEY_SUBAGENT_LATEST_TOOL_SUMMARY", "A subagent row's latest tool summary.", "internal/store", "metaKeySubagentLatestToolSummary"),
			stringConst("META_KEY_SUBAGENT_LATEST_TOOL_TURN", "The turn index of a subagent row's latest tool.", "internal/store", "metaKeySubagentLatestToolTurn"),
			stringConst("META_KEY_SUBAGENT_LATEST_TOOL_ITEM", "The item index of a subagent row's latest tool.", "internal/store", "metaKeySubagentLatestToolItem"),
			stringConst("META_KEY_SUBAGENT_RUN_STATE", "A background agent's run state.", "internal/store", "MetaKeySubagentRunState"),
			stringConst("META_KEY_SUBAGENT_PARKED_COMMANDS", "The commands a parked background agent waits on.", "internal/store", "MetaKeySubagentParkedCommands"),
			stringConst("META_KEY_SUBAGENT_PARKED_REPORT_ID", "The report row of a parked background agent.", "internal/store", "MetaKeySubagentParkedReportID"),
			stringConst("META_KEY_SUBAGENT_PARKED_REPORT_PREVIEW", "The report preview of a parked background agent.", "internal/store", "MetaKeySubagentParkedReportPreview"),
			{
				name: "SUBAGENT_RUN_STATES",
				doc:  "Every run state a background agent's row records.",
				from: []string{"internal/store.AgentRunRunning", "internal/store.AgentRunParked", "internal/store.AgentRunDone", "internal/store.AgentRunEnded"},
				ts:   constTuple("internal/store", "AgentRunRunning", "AgentRunParked", "AgentRunDone", "AgentRunEnded"),
			},
			stringConst("ITEM_STATUS_PARKED", "The status of an agent's stopped launch while it waits on commands.", "internal/store", "ItemStatusParked"),
			stringConst("META_KEY_PARKED_COMMANDS", "The commands a parked stop waits on.", "internal/store", "MetaKeyParkedCommands"),
			stringConst("META_KEY_PARKED_REPORT_ITEM_ID", "The report row of a parked stop.", "internal/store", "MetaKeyParkedReportItemID"),
			stringConst("META_KEY_RUN_STARTED_AT", "When an agent's run started.", "internal/store", "MetaKeyRunStartedAt"),
			stringConst("META_KEY_RUN_WOKE", "Whether an agent's run woke from a park.", "internal/store", "MetaKeyRunWoke"),
			{
				name: "BACKEND_SET_ACTIONS",
				doc:  "Every action a backend:set-changed frame carries.",
				from: []string{"internal/attachedbackends.SetAction"},
				ts:   typedConstants("internal/attachedbackends", "SetAction"),
			},
			{
				name: "BACKEND_REMOVAL_REASONS",
				doc:  "Every reason a removed computer's frame names. The empty reason is the omitted field.",
				from: []string{"internal/attachedbackends.RemovalReason"},
				ts:   typedConstants("internal/attachedbackends", "RemovalReason"),
			},
		},
	},
	{
		name: "toolConstants.ts",
		doc:  "The built-in MCP servers, their tools, and the browser companion's action kinds, as the Go tool packages declare them.",
		exports: []export{
			stringConst("BROWSER_TOOLS_SERVER", "The browser tools server's MCP name.", "internal/browser", "ServerName"),
			stringConst("REMOTE_TOOLS_SERVER", "The remote tools server's MCP name.", "internal/app", "remoteMCPName"),
			stringConst("THREAD_TOOLS_SERVER", "The thread tools server's MCP name.", "internal/threadtools", "MCPServerName"),
			stringConst("WORKFLOW_TOOLS_SERVER", "The workflow tools server's MCP name.", "internal/workflowtools", "MCPServerName"),
			stringConst("TRACKER_TOOLS_SERVER", "The tracker tools server's MCP name.", "internal/trackertools", "MCPServerName"),
			stringConst("READONLY_TOOLS_SERVER", "The read-only tools server's MCP name.", "internal/readonlytools", "MCPServerName"),
			stringTuple("THREAD_TOOL_NAMES", "Every tool the thread tools server lists, in its order.", "internal/threadtools", "ToolNames"),
			{
				name: "READONLY_TOOL_NAMES",
				doc:  "Every tool the read-only tools server lists, in its table's order.",
				from: []string{"internal/readonlytools.toolTable"},
				ts:   tableField("internal/readonlytools", "toolTable", "name"),
			},
			{
				name: "BROWSER_COMPANION_NUMBERED_KINDS",
				doc: "Every browser companion action kind the backend accepts, and whether it carries a number in its pane " +
					"mount's order: true for a kind whose place is placeNumbered or placeIfFromPane.",
				from: []string{"internal/app.companionSpecs", "internal/app.placeNumbered", "internal/app.placeIfFromPane"},
				ts:   numberedCompanionKinds,
			},
		},
	},
	{
		name: "claudeSessionConstants.ts",
		doc:  "The bounds and grammar the Claude session axis editors validate against before a save, as internal/settings declares them.",
		exports: []export{
			intConst("CLAUDE_SUBAGENT_LIMIT_MAX", "The largest Claude subagent limit.", "internal/settings", "MaxClaudeSubagentLimit"),
			intConst("CLAUDE_TOOL_MEMORY_LIMIT_MAX_LEN", "The longest Claude tool memory limit value.", "internal/settings", "MaxClaudeToolMemoryLimitLen"),
			intConst("CLAUDE_THINKING_BUDGET_MIN", "The smallest Claude thinking budget, in tokens.", "internal/settings", "MinClaudeThinkingBudgetTokens"),
			intConst("CLAUDE_THINKING_BUDGET_MAX", "The largest Claude thinking budget, in tokens.", "internal/settings", "MaxClaudeThinkingBudgetTokens"),
			{
				name: "CLAUDE_TOOL_MEMORY_SIZE",
				doc:  "The grammar of a Claude tool memory limit the CLI accepts.",
				from: []string{"internal/settings.claudeToolMemoryLimitSize"},
				ts: func(p *program) (string, error) {
					v, err := p.variable("internal/settings", "claudeToolMemoryLimitSize")
					if err != nil {
						return "", err
					}
					r, err := asRegex(v)
					if err != nil {
						return "", err
					}
					return tsRegex(r)
				},
			},
		},
	},
	{
		name: "promptOverrideConstants.ts",
		doc:  "The prompt override placeholders and the Codex tool toggles the provider settings page offers, as the Go prompt override and Codex packages declare them.",
		exports: []export{
			{
				name: "PROMPT_PLACEHOLDERS",
				doc:  "Every placeholder a prompt override may use, what it renders to, and the providers that render it.",
				from: []string{"internal/promptoverride.Placeholders"},
				ts:   promptPlaceholders,
			},
			{
				name: "CODEX_DISABLED_TOOL_TOGGLE_IDS",
				doc:  "Every Codex tool toggle id the settings may disable, sorted.",
				from: []string{"internal/provider/codex.disabledToolConfigKeys"},
				ts: func(p *program) (string, error) {
					v, err := p.variable("internal/provider/codex", "disabledToolConfigKeys")
					if err != nil {
						return "", err
					}
					keys, err := mapKeys(v)
					if err != nil {
						return "", err
					}
					return tsTuple(tsStrings(keys)), nil
				},
			},
		},
	},
	{
		name: "paneBridgeConstants.ts",
		doc:  "The message prefixes and window globals the SPA's browser pane and the Windows launcher use to reach each other.",
		exports: []export{
			stringConst("PANE_GEOMETRY_MESSAGE_PREFIX", "What a pane geometry report starts with.", "internal/webview2host", "GeometryMessagePrefix"),
			stringConst("PANE_GEOMETRY_CAPABILITY_GLOBAL", "The window property a window that reads pane geometry sets.", "internal/webview2host", "GeometryCapabilityGlobal"),
			stringConst("PANE_FOCUS_MESSAGE_PREFIX", "What a pane focus intent starts with.", "internal/webview2host", "FocusMessagePrefix"),
			stringConst("PANE_FOCUS_CAPABILITY_GLOBAL", "The window property a window that reads focus intents sets.", "internal/webview2host", "FocusCapabilityGlobal"),
		},
	},
	{
		name: "shellChordConstants.ts",
		doc:  "The message prefixes, event and window globals the SPA and its native window route shell chords through.",
		exports: []export{
			stringConst("SHELL_CHORD_CAPABILITY_GLOBAL", "The window property a window that routes shell chords sets.", "internal/uikeys", "CapabilityGlobal"),
			stringConst("SHELL_CHORD_READY_EVENT", "The event the window raises once it routes shell chords.", "internal/uikeys", "ReadyEvent"),
			stringConst("SHELL_CHORD_HANDLER_GLOBAL", "The window property the SPA's shell chord handler is installed at.", "internal/uikeys", "HandlerGlobal"),
			stringConst("SHELL_CHORD_ROUTE_MESSAGE", "What the SPA's report of whether it takes the reload chord starts with.", "internal/uikeys", "routeMessage"),
			stringConst("SHELL_CHORD_RELOAD_APP_MESSAGE", "What the SPA's request to reload the app starts with.", "internal/uikeys", "reloadAppMessage"),
		},
	},
	{
		name: "linkConstants.ts",
		doc:  "The URL schemes a rendered link never opens, as the Go opener refuses them.",
		exports: []export{
			{
				name: "DENIED_LINK_SCHEMES",
				doc:  "Every scheme the opener refuses, sorted.",
				from: []string{"internal/externalurl.deniedSchemes"},
				ts: func(p *program) (string, error) {
					v, err := p.variable("internal/externalurl", "deniedSchemes")
					if err != nil {
						return "", err
					}
					keys, err := mapKeys(v)
					if err != nil {
						return "", err
					}
					return tsTuple(tsStrings(keys)), nil
				},
			},
		},
	},
	{
		name: "harnessConstants.ts",
		doc:  "What ao-harness and the harness boot accept, for the page's harness code and the tests that answer as an older computer.",
		exports: []export{
			stringTuple("MONITOR_COMPATIBILITY_LEGS", "Every monitor compatibility leg ao-harness accepts.", "cmd/ao-harness", "monitorCompatibilityLegs"),
			stringTuple("OLDER_COMPUTER_RESULTLESS", "The methods the harness's v0.0.19 computer serves and answers with null.", "internal/boot", "resultlessAtV0019"),
			stringTuple("OLDER_COMPUTER_SETTINGS_AFTER", "The non-omitempty settings keys the harness's v0.0.19 computer leaves out of every settings answer.", "internal/boot", "settingsAfterV0019"),
		},
	},
	{
		name: "findFoldTable.ts",
		doc:  "The find fold table: Go's package unicode simple lower case at internal/stringsx.FindFoldUnicodeVersion, generated into internal/stringsx and restated here so the page folds by the same table, not by its engine's.",
		exports: []export{
			{
				name: "FIND_FOLD_RANGES",
				doc:  "Every code point the find rule folds, as (lo, hi, delta, stride) runs in code point order: lo..hi at stride, each to itself plus delta.",
				from: []string{"internal/stringsx.findFoldRanges"},
				ts:   foldRanges,
			},
		},
	},
}

// stringVar answers a package-level []string variable.
func (p *program) stringVar(rel, name string) ([]string, error) {
	v, err := p.variable(rel, name)
	if err != nil {
		return nil, err
	}
	return asStrings(v)
}

func stringConst(tsName, doc, rel, name string) export {
	return export{name: tsName, doc: doc, from: []string{rel + "." + name}, ts: func(p *program) (string, error) {
		v, err := p.constant(rel, name)
		if err != nil {
			return "", err
		}
		s, err := asString(v)
		return tsString(s), err
	}}
}

func intConst(tsName, doc, rel, name string) export {
	return export{name: tsName, doc: doc, from: []string{rel + "." + name}, ts: func(p *program) (string, error) {
		v, err := p.constant(rel, name)
		if err != nil {
			return "", err
		}
		n, err := asInt(v)
		return tsInt(n), err
	}}
}

func stringTuple(tsName, doc, rel, name string) export {
	return export{name: tsName, doc: doc, from: []string{rel + "." + name}, ts: func(p *program) (string, error) {
		values, err := p.stringVar(rel, name)
		if err != nil {
			return "", err
		}
		return tsTuple(tsStrings(values)), nil
	}}
}

func intTuple(tsName, doc, rel, name string) export {
	return export{name: tsName, doc: doc, from: []string{rel + "." + name}, ts: func(p *program) (string, error) {
		v, err := p.variable(rel, name)
		if err != nil {
			return "", err
		}
		l, err := asList(v)
		if err != nil {
			return "", err
		}
		items := make([]string, 0, len(l))
		for _, item := range l {
			n, err := asInt(item)
			if err != nil {
				return "", err
			}
			items = append(items, tsInt(n))
		}
		return tsTuple(items), nil
	}}
}

// constTuple renders the named string constants as a tuple, in that order.
func constTuple(rel string, names ...string) func(p *program) (string, error) {
	return func(p *program) (string, error) {
		items := make([]string, 0, len(names))
		for _, name := range names {
			v, err := p.constant(rel, name)
			if err != nil {
				return "", err
			}
			s, err := asString(v)
			if err != nil {
				return "", err
			}
			items = append(items, tsString(s))
		}
		return tsTuple(items), nil
	}
}

// typedConstants renders every non-empty string constant of a type, in
// declaration order.
func typedConstants(rel, typeName string) func(p *program) (string, error) {
	return func(p *program) (string, error) {
		values, err := p.constantsOf(rel, typeName)
		if err != nil {
			return "", err
		}
		var items []string
		for _, v := range values {
			s, err := asString(v)
			if err != nil {
				return "", err
			}
			if s != "" {
				items = append(items, tsString(s))
			}
		}
		return tsTuple(items), nil
	}
}

// tableField renders one string field of every row of a struct table.
func tableField(rel, name, field string) func(p *program) (string, error) {
	return func(p *program) (string, error) {
		v, err := p.variable(rel, name)
		if err != nil {
			return "", err
		}
		rows, err := asList(v)
		if err != nil {
			return "", err
		}
		items := make([]string, 0, len(rows))
		for _, row := range rows {
			s, err := asStruct(row)
			if err != nil {
				return "", err
			}
			value, err := asString(s[field])
			if err != nil {
				return "", fmt.Errorf("%s.%s: %w", name, field, err)
			}
			items = append(items, tsString(value))
		}
		return tsTuple(items), nil
	}
}

func executeScopes(p *program) (string, error) {
	scopes, err := p.stringVar("internal/transport", "Scopes")
	if err != nil {
		return "", err
	}
	tiers, err := p.variable("internal/transport", "scopeTiers")
	if err != nil {
		return "", err
	}
	entries, err := asMap(tiers)
	if err != nil {
		return "", err
	}
	executeValue, err := p.constant("internal/transport", "TierExecute")
	if err != nil {
		return "", err
	}
	execute, err := asInt(executeValue)
	if err != nil {
		return "", err
	}
	tierOf := map[string]int64{}
	for _, entry := range entries {
		scope, err := asString(entry.key)
		if err != nil {
			return "", err
		}
		if tierOf[scope], err = asInt(entry.value); err != nil {
			return "", err
		}
	}
	var items []string
	for _, scope := range scopes {
		tier, ok := tierOf[scope]
		if !ok {
			return "", fmt.Errorf("scope %q has no tier", scope)
		}
		if tier == execute {
			items = append(items, tsString(scope))
		}
	}
	return tsTuple(items), nil
}

func frontendTimers(p *program) (string, error) {
	v, err := p.variable("internal/boot", "harnessTimers")
	if err != nil {
		return "", err
	}
	rows, err := asList(v)
	if err != nil {
		return "", err
	}
	var items []string
	for _, row := range rows {
		timer, err := asStruct(row)
		if err != nil {
			return "", err
		}
		if _, backend := timer["field"]; backend {
			continue
		}
		name, err := asString(timer["name"])
		if err != nil {
			return "", err
		}
		items = append(items, tsString(name))
	}
	if len(items) == 0 {
		return "", fmt.Errorf("harnessTimers has no page timer")
	}
	return tsTuple(items), nil
}

func legacyRefusals(p *program) (string, error) {
	v, err := p.variable("internal/dispatchrefusal", "legacy")
	if err != nil {
		return "", err
	}
	rows, err := asList(v)
	if err != nil {
		return "", err
	}
	items := make([]string, 0, len(rows))
	for _, row := range rows {
		entry, err := asStruct(row)
		if err != nil {
			return "", err
		}
		code, err := asString(entry["code"])
		if err != nil {
			return "", err
		}
		kind, err := asString(entry["kind"])
		if err != nil {
			return "", err
		}
		text, err := asRegex(entry["text"])
		if err != nil {
			return "", err
		}
		pattern, err := tsRegex(text)
		if err != nil {
			return "", err
		}
		items = append(items, fmt.Sprintf("{ code: %s, kind: %s, text: %s }", tsString(code), tsString(kind), pattern))
	}
	return tsTuple(items), nil
}

func numberedCompanionKinds(p *program) (string, error) {
	v, err := p.variable("internal/app", "companionSpecs")
	if err != nil {
		return "", err
	}
	specs, err := asMap(v)
	if err != nil {
		return "", err
	}
	numbered := map[int64]bool{}
	for _, name := range []string{"placeNumbered", "placeIfFromPane"} {
		place, err := p.constant("internal/app", name)
		if err != nil {
			return "", err
		}
		n, err := asInt(place)
		if err != nil {
			return "", err
		}
		numbered[n] = true
	}
	kinds := map[string]bool{}
	for _, entry := range specs {
		kind, err := asString(entry.key)
		if err != nil {
			return "", err
		}
		spec, err := asStruct(entry.value)
		if err != nil {
			return "", err
		}
		var place int64
		if spec["place"] != nil {
			if place, err = asInt(spec["place"]); err != nil {
				return "", fmt.Errorf("%s: %w", kind, err)
			}
		}
		kinds[kind] = numbered[place]
	}
	names := make([]string, 0, len(kinds))
	for kind := range kinds {
		names = append(names, kind)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString("{\n")
	for _, kind := range names {
		fmt.Fprintf(&b, "  %s: %t,\n", tsKey(kind), kinds[kind])
	}
	b.WriteString("} as const")
	return b.String(), nil
}

func promptPlaceholders(p *program) (string, error) {
	v, err := p.variable("internal/promptoverride", "Placeholders")
	if err != nil {
		return "", err
	}
	rows, err := asList(v)
	if err != nil {
		return "", err
	}
	items := make([]string, 0, len(rows))
	for _, row := range rows {
		placeholder, err := asStruct(row)
		if err != nil {
			return "", err
		}
		token, err := asString(placeholder["Token"])
		if err != nil {
			return "", err
		}
		meaning, err := asString(placeholder["Meaning"])
		if err != nil {
			return "", err
		}
		providers, err := asStrings(placeholder["Providers"])
		if err != nil {
			return "", err
		}
		items = append(items, fmt.Sprintf("{\n    token: %s,\n    meaning: %s,\n    providers: %s,\n  }",
			tsString(token), tsString(meaning), "["+strings.Join(tsStrings(providers), ", ")+"]"))
	}
	return "[\n  " + strings.Join(items, ",\n  ") + ",\n] as const", nil
}

func foldRanges(p *program) (string, error) {
	v, err := p.variable("internal/stringsx", "findFoldRanges")
	if err != nil {
		return "", err
	}
	rows, err := asList(v)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("new Int32Array([\n")
	for _, row := range rows {
		r, err := asStruct(row)
		if err != nil {
			return "", err
		}
		var fields [4]int64
		for i, name := range []string{"lo", "hi", "delta", "stride"} {
			if fields[i], err = asInt(r[name]); err != nil {
				return "", err
			}
		}
		fmt.Fprintf(&b, "  0x%04x, 0x%04x, %d, %d,\n", fields[0], fields[1], fields[2], fields[3])
	}
	b.WriteString("])")
	return b.String(), nil
}
