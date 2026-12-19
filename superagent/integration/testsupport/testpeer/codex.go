package testpeer

// CodexConfigReadResult answers the SDK's read-only config/read probe. Newer
// SDKs default features.multi_agent_v2 when config/read omits it; an explicit
// false preserves the thread request shape used by older fixtures.
func CodexConfigReadResult() map[string]any {
	return map[string]any{
		"config": map[string]any{
			"features": map[string]any{"multi_agent_v2": false},
		},
		"origins": map[string]any{},
	}
}
