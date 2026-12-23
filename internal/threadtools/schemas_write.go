package threadtools

import (
	"fmt"

	"agent-overflow/internal/agenthome"
)

// The nine tools that change something: spawn, send, ask, reply, status,
// cancel, update, group and remind.

func spawnSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"prompt": map[string]any{"type": "string", "minLength": 1},
		"title":  map[string]any{"type": "string", "maxLength": MaxTitleRunes},
		"from_thread": map[string]any{
			"type":        "string",
			"description": "Fork thread id (placed like any spawn; exclusive with workspace_path/worktree/base).",
		},
		"project_id":     map[string]any{"type": "string", "description": "Id, slug or name; defaults to yours; required remotely."},
		"workspace_path": map[string]any{"type": "string", "description": "Existing project root or Git-registered checkout from thread_options(project_id). Use worktree for a branch or tag."},
		"worktree": map[string]any{
			"type":        "string",
			"description": "Branch or tag to run on: reuses checked-out branch, checks out existing local/remote branch or tag (detached; refs/heads/ or refs/tags/), or creates new branch from base.",
		},
		"base": map[string]any{
			"type":        "string",
			"description": "Base branch or tag for new worktree (origin's head unless base_local). Refused for existing branches/tags.",
		},
		"base_local": map[string]any{"type": "boolean", "description": "Use local head without fetching origin."},
		"group": map[string]any{
			"type":        "string",
			"maxLength":   MaxTitleRunes,
			"description": "Sidebar group name (implies grouped; never for your workers).",
		},
		"placement": placementProperty("owned (default): your worker, no sidebar row. standalone/grouped: a row, only for the user's threads."),
		"provider":  map[string]any{"type": "string"},
		"model":     map[string]any{"type": "string", "description": "Model or unversioned family (e.g. claude-opus, gpt-sol -> newest)."},
		"effort":    map[string]any{"type": "string"},
		"mode":      map[string]any{"type": "string", "enum": []string{"chat", "plan"}},
		"runtime_mode": map[string]any{
			"type":        "string",
			"enum":        runtimeModeEnum(),
			"description": "Read-only restricts writes and shell access. See thread_options for provider differences.",
		},
	}
	properties["profile"] = map[string]any{
		"type":        "string",
		"description": "Agent profile name (see thread_options).",
	}
	properties["instructions"] = map[string]any{
		"type":        "string",
		"maxLength":   MaxSpawnInstructionsBytes,
		"description": "Persistent system prompt addition.",
	}
	if !shape.AssistantsOff {
		properties["home_files"] = homeFilesProperty()
	}
	waitProperties(properties, 0, shape.maxWaitSeconds(), true)
	computerIDProperty(shape, properties, "the project")
	description := "Spawn a worker thread with prompt (returns thread_id and token). Omitted settings inherit yours."
	return tool("thread_spawn", description, properties, "prompt")
}

// homeFilesProperty is home_files on thread_spawn and thread_send.
func homeFilesProperty() map[string]any {
	return map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string", "minLength": 1},
		"minItems":    1,
		"maxItems":    agenthome.MaxHomeFiles,
		"description": "Current assistant only: home files prepended.",
	}
}

func sendSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"thread_id": map[string]any{"type": "string"},
		"message":   map[string]any{"type": "string", "minLength": 1},
	}
	if !shape.AssistantsOff {
		properties["home_files"] = homeFilesProperty()
	}
	waitProperties(properties, 0, shape.maxWaitSeconds(), false)
	computerIDProperty(shape, properties, "the thread")
	description := "Send a message to a thread" + pairedSuffix(shape, " (local or remote)") + " (not self); it steers a running turn. Returns a token."
	return tool("thread_send", description, properties, "thread_id", "message")
}

func askSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"thread_id": map[string]any{"type": "string"},
		"question":  map[string]any{"type": "string", "minLength": 1},
	}
	maxWait := shape.maxWaitSeconds()
	defaultWait := min(DefaultAskWaitSeconds, maxWait)
	waitProperties(properties, defaultWait, maxWait, false)
	computerIDProperty(shape, properties, "the thread")
	description := fmt.Sprintf("Ask a one-shot question on a hidden read-only throwaway fork (never touches the real thread; not self). Waits %d seconds by default.", defaultWait)
	return tool("thread_ask", description, properties, "thread_id", "question")
}

func replySchema() map[string]any {
	properties := map[string]any{
		"token": map[string]any{"type": "string", "description": "Token from the incoming Agent request footer or worker question/approval wake."},
		"text":  map[string]any{"type": "string", "minLength": 1, "description": "Self-contained answer or approval reason."},
		"decision": map[string]any{
			"type":        "string",
			"enum":        []string{DecisionAllow, DecisionDeny},
			"description": "Worker approval.",
		},
		"answers": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string", "minLength": 1},
			"minItems":    1,
			"maxItems":    MaxReplyAnswers,
			"description": "Multi-part worker question answers.",
		},
	}
	description := "Reply once to a request or a worker's question or approval."
	return tool("thread_reply", description, properties, "token", "text")
}

func statusSchema() map[string]any {
	properties := map[string]any{
		"tokens": map[string]any{
			"type":     "array",
			"items":    map[string]any{"type": "string"},
			"minItems": 1,
			"maxItems": MaxStatusTokens,
		},
		"thread_ids": map[string]any{
			"type":     "array",
			"items":    map[string]any{"type": "string"},
			"minItems": 1,
			"maxItems": MaxStatusTokens,
		},
		"notify": map[string]any{
			"type":    "boolean",
			"default": false,
		},
		"max_bytes": map[string]any{
			"type":    "integer",
			"minimum": MinShowBytes,
			"maximum": MaxShowBytes,
			"default": DefaultShowBytes,
		},
		"to_file": map[string]any{"type": "boolean", "default": false, "description": "Write full answer to file once settled."},
		"cursor":  map[string]any{"type": "string"},
	}
	description := "Read your requests by tokens or live threads by thread_ids (up to 8). Omit both to list requests, loops and watches. With one open request, notify true enables outcome delivery."
	return tool("thread_status", description, properties)
}

func cancelSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"token":     map[string]any{"type": "string"},
		"thread_id": map[string]any{"type": "string"},
		"label":     map[string]any{"type": "string", "description": "Loop or watch label."},
	}
	computerIDProperty(shape, properties, "the thread")
	description := "Stop work you started (pass one of token, thread_id, label). Interrupts without reverting."
	return tool("thread_cancel", description, properties)
}

func updateSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"thread_ids": map[string]any{
			"type":     "array",
			"items":    map[string]any{"type": "string"},
			"minItems": 1,
			"maxItems": MaxUpdateThreads,
		},
		"title":     map[string]any{"type": "string"},
		"archived":  map[string]any{"type": "boolean", "description": "Refused on self."},
		"pin":       map[string]any{"type": "string", "enum": []string{PinFront, PinBack, PinNone}},
		"group":     map[string]any{"type": []string{"string", "null"}, "description": "Group name (null ungroups)."},
		"placement": placementProperty("standalone, grouped, or owned (workers only)."),
	}
	description := "Batch-update threads (title, archived, pin, group, placement)."
	return tool("thread_update", description, properties, "thread_ids")
}

func groupSchema(shape Shape) map[string]any {
	properties := map[string]any{
		"group":      map[string]any{"type": "string"},
		"group_id":   map[string]any{"type": "string"},
		"project_id": map[string]any{"type": "string"},
		"rename":     map[string]any{"type": "string", "maxLength": MaxTitleRunes},
		"delete":     map[string]any{"type": "boolean", "description": "Ungroups threads."},
	}
	computerIDProperty(shape, properties, "the group")
	description := "Rename or delete a thread group (pass group or group_id, and rename or delete)."
	return tool("thread_group", description, properties)
}

func remindSchema(floor int) map[string]any {
	properties := map[string]any{
		"after_seconds": map[string]any{"type": "integer", "minimum": 1},
		"at":            map[string]any{"type": "string", "description": "RFC 3339 wake time."},
		"every_seconds": map[string]any{"type": "integer", "minimum": floor, "maximum": MaxWakeIntervalSeconds},
		"label":         map[string]any{"type": "string", "minLength": 1, "maxLength": MaxWakeLabelRunes, "description": "Required only with every_seconds. Omit for one-time reminders."},
		"note":          map[string]any{"type": "string", "minLength": 1, "maxLength": MaxNoteRunes, "description": "Brief wake cue (thread keeps its context)."},
	}
	description := "Wake this thread with note: once (after_seconds or at) or as a loop (every_seconds and label; reusing a label replaces the loop)."
	return tool("thread_remind", description, properties, "note")
}

func pairedSuffix(shape Shape, text string) string {
	if shape.Paired() {
		return text
	}
	return ""
}

// placementProperty is placement on thread_spawn and thread_update.
func placementProperty(description string) map[string]any {
	return map[string]any{
		"type":        "string",
		"enum":        []string{PlacementOwned, PlacementGrouped, PlacementStandalone},
		"description": description,
	}
}
