package trigger

// Descriptor contains the configuration Compose uses to check resource bindings
// and isolate the child process environment. It contains no credential values.
type Descriptor struct {
	Source                         string
	CoreTokenEnv, UpstreamTokenEnv string
	StatusListen, DatabasePath     string
	UpstreamTokenFile              string
	FeedbackPath                   string
}
