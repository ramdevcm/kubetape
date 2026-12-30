package main

// Event is the wire event defined in CONTRACT.md (agent -> hub -> UI).
type Event struct {
	ID         string    `json:"id"`
	Timestamp  string    `json:"timestamp"` // RFC3339
	Node       string    `json:"node"`
	Src        Endpoint  `json:"src"`
	Dst        Endpoint  `json:"dst"`
	Protocol   string    `json:"protocol"`
	Request    *Request  `json:"request"`
	Response   *Response `json:"response"`
	DurationMs float64   `json:"durationMs"`
	// Journey is the value of the configured journey header (KUBETAPE_JOURNEY_HEADERS)
	// carried by the request; set by tox at ingest, empty for untagged traffic.
	Journey string `json:"journey,omitempty"`
	// ViaThread is set by the agent on an untagged outbound call: the id of the
	// tagged inbound event the same kernel thread was serving, alone, when it
	// wrote the request. The hub uses it for exact "thread" attribution.
	ViaThread string `json:"viaThread,omitempty"`
}

type Endpoint struct {
	IP        string `json:"ip"`
	Port      int    `json:"port"`
	Pod       string `json:"pod"`
	Namespace string `json:"namespace"`
}

type Request struct {
	Method        string            `json:"method"`
	Path          string            `json:"path"`
	Headers       map[string]string `json:"headers"`
	Body          string            `json:"body"`
	BodyTruncated bool              `json:"bodyTruncated"`
	BodyEncoding  string            `json:"bodyEncoding,omitempty"` // "base64" when binary
}

type Response struct {
	Status        int               `json:"status"`
	Headers       map[string]string `json:"headers"`
	Body          string            `json:"body"`
	BodyTruncated bool              `json:"bodyTruncated"`
	BodyEncoding  string            `json:"bodyEncoding,omitempty"`
}
