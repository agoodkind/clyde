package render

// EventWebSearchCall identifies a server-side web search execution step.
const EventWebSearchCall EventKind = "web_search_call"

// WebSearchCall reports a server-side web search execution step.
// Responses writers emit web_search_call output items for these events;
// Chat Completions writers ignore them.
type WebSearchCall struct {
	ID     string
	Status string
	Query  string
	Replay *SyntheticPart `json:"-"`
}

func (WebSearchCall) isEvent()             {}
func (WebSearchCall) eventKind() EventKind { return EventWebSearchCall }
