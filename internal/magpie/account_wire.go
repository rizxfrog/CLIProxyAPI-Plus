package magpie

import "github.com/MoeForge/moego/json"

// Only locally approved capabilities are exposed by the Go lease. JS never
// supplies the host account identity, storage path or transaction revision.
type accountCapabilities struct {
	Auth        bool  `json:"auth"`
	Models      bool  `json:"models"`
	Refresh     bool  `json:"refresh"`
	KeepAlive   bool  `json:"keepAlive"`
	RefreshLead int64 `json:"refreshLead"`
	Rotating    bool  `json:"rotating"`
	Single      bool  `json:"single"`
	Import      bool  `json:"import"`
	Same        bool  `json:"same"`
	Usage       bool  `json:"usage"`
	Loader      bool  `json:"loader"`
}

type LoginOption struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Hint  string `json:"hint,omitempty"`
}

type LoginPrompt struct {
	Key         string        `json:"key"`
	Type        string        `json:"type"`
	Message     string        `json:"message"`
	Placeholder string        `json:"placeholder,omitempty"`
	Options     []LoginOption `json:"options,omitempty"`
}

type LoginMethod struct {
	Type        string        `json:"type"`
	Label       string        `json:"label"`
	Keyless     bool          `json:"keyless,omitempty"`
	KeyAsked    bool          `json:"keyAsked,omitempty"`
	Placeholder string        `json:"placeholder,omitempty"`
	Prompts     []LoginPrompt `json:"prompts,omitempty"`
}

type accountRequest struct {
	Op       string            `json:"op"`
	Provider string            `json:"provider"`
	Method   int               `json:"method"`
	Inputs   map[string]string `json:"inputs,omitempty"`
	Key      string            `json:"key,omitempty"`
	Code     string            `json:"code,omitempty"`
	Session  string            `json:"session,omitempty"`
	Texts    []string          `json:"texts,omitempty"`
	Auth     json.RawMessage   `json:"auth,omitempty"`
	Other    json.RawMessage   `json:"other,omitempty"`
	Account  string            `json:"account,omitempty"`
	Revision string            `json:"revision,omitempty"`
	Details  bool              `json:"details,omitempty"`
}

type accountReply struct {
	Methods      []LoginMethod           `json:"methods,omitempty"`
	Prompts      []LoginPrompt           `json:"prompts,omitempty"`
	Step         string                  `json:"step,omitempty"`
	URL          string                  `json:"url,omitempty"`
	Instructions string                  `json:"instructions,omitempty"`
	Auth         json.RawMessage         `json:"auth,omitempty"`
	Usage        json.RawMessage         `json:"usage,omitempty"`
	Items        []json.RawMessage       `json:"items,omitempty"`
	Same         *bool                   `json:"same,omitempty"`
	Models       []string                `json:"models,omitempty"`
	Details      map[string]modelDetails `json:"details,omitempty"`
	Fallback     bool                    `json:"fallback,omitempty"`
}
