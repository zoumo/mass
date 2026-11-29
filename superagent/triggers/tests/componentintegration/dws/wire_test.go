package dws_test

// These types describe the YAML we pass to the CLI and the fields read from
// the public HTTP status response.
type dwsConfig struct {
	DWS           string          `yaml:"dwsExecutable"`
	Profile       string          `yaml:"profile"`
	Source        string          `yaml:"source"`
	AccountID     string          `yaml:"accountId"`
	SelfID        string          `yaml:"selfOpenDingtalkId"`
	InstanceID    string          `yaml:"instanceId"`
	CoreEndpoint  string          `yaml:"coreEndpoint"`
	TokenEnv      string          `yaml:"coreTokenEnv"`
	Listen        string          `yaml:"statusListen"`
	Direct        directConfig    `yaml:"direct,omitempty"`
	SelfChat      selfChatConfig  `yaml:"selfChat,omitempty"`
	Groups        []groupConfig   `yaml:"groups,omitempty"`
	Feedback      *feedbackConfig `yaml:"feedback,omitempty"`
	DatabasePath  string          `yaml:"databasePath"`
	Capacity      int             `yaml:"bufferCapacity"`
	RetryMillis   int             `yaml:"retryMillis"`
	RequestMillis int             `yaml:"requestTimeoutMillis"`
}

type directConfig struct {
	Enabled bool        `yaml:"enabled"`
	Match   []matchRule `yaml:"match,omitempty"`
}

type selfChatConfig struct {
	Enabled        bool        `yaml:"enabled"`
	ConversationID string      `yaml:"conversationId,omitempty"`
	Match          []matchRule `yaml:"match,omitempty"`
}

type groupConfig struct {
	ConversationID string      `yaml:"conversationId"`
	Match          []matchRule `yaml:"match"`
	Prompt         string      `yaml:"prompt,omitempty"`
	ReplyEnabled   bool        `yaml:"replyEnabled,omitempty"`
}

type matchRule struct {
	Prefix   *string `yaml:"prefix,omitempty"`
	Contains *string `yaml:"contains,omitempty"`
	Regex    *string `yaml:"regex,omitempty"`
}

type feedbackConfig struct {
	StatePath string      `yaml:"statePath"`
	Thinking  textEmotion `yaml:"thinking"`
	Done      textEmotion `yaml:"done"`
}

type textEmotion struct {
	ID           string `json:"emotionId" yaml:"emotionId"`
	BackgroundID string `json:"backgroundId" yaml:"backgroundId"`
	Name         string `json:"name" yaml:"name"`
	Text         string `json:"text" yaml:"text"`
}

type statusSnapshot struct {
	Connection        string `json:"connection"`
	ConsumerReady     bool   `json:"consumerReady"`
	ReadyConsumers    int    `json:"readyConsumers"`
	Consumers         int    `json:"consumers"`
	Admission         string `json:"admission"`
	Backlog           int    `json:"backlog"`
	Held              int    `json:"held"`
	OutboundEchoes    int    `json:"outboundEchoes"`
	PermanentFailures int    `json:"permanentFailures"`
	Capacity          int    `json:"capacity"`
	LastReceivedAt    string `json:"lastReceivedAt,omitempty"`
	LastErrorAt       string `json:"lastErrorAt,omitempty"`
	LastError         string `json:"lastError,omitempty"`
	StopReason        string `json:"stopReason,omitempty"`
	Accepted          int    `json:"accepted"`
	Duplicates        int    `json:"duplicates"`
	Rejected          int    `json:"rejected"`
	Unmatched         int    `json:"unmatched"`
	OwnDMFiltered     int    `json:"ownDirectFiltered"`
}

const (
	directEvent = "user_im_message_receive_o2o_all"
	selfEvent   = "user_im_message_receive_o2o"
	groupEvent  = "user_im_message_receive_group"
)
