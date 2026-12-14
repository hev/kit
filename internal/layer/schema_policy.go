package layer

// IndexedAttributes is the complete query index policy. IDs are provider built-ins.
// Keep schemas/layer/policy.json in sync; additions require a concrete query.
var IndexedAttributes = map[string][]string{
	"sessions":     {"dispatch_tag", "order", "trace_id", "session_id", "harness", "host", "project", "model", "start", "instance", "pr", "end", "repo_url", "tool_names", "tool_count", "total_tokens", "cost", "wall_ms", "commits", "workdir", "branch", "outcome_checked", "summary_backfilled", "skills", "context_digest"},
	"chunks":       {"dispatch_tag", "order", "session_id", "harness", "project", "ts", "plan", "workdir", "seq", "part", "role", "block_type"},
	"blocks":       {"session_id", "seq"},
	"evals":        {"session_id"},
	"instructions": {"path", "project", "host"},
	// The Asks list scans a window by start, then loads whole traces by
	// trace_id and untraced runs by run.
	"spans": {"trace_id", "run", "start"},
	// Skills search scopes to the installed pins (commit In) and one pack.
	"skills": {"pack", "commit"},
}

func indexedSchema(schema map[string]any, kind string) map[string]any {
	for _, definition := range schema {
		definition.(map[string]any)["filterable"] = false
	}
	for _, field := range IndexedAttributes[kind] {
		if definition, ok := schema[field]; ok {
			definition.(map[string]any)["filterable"] = true
		}
	}
	return schema
}
