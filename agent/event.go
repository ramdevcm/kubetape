package main

// Wire types — mirror kubetape/CONTRACT.md exactly. Kept in an untagged file so
// they compile and test on any OS (the eBPF loader is Linux-only).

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
	BodyEncoding  string            `json:"bodyEncoding,omitempty"`
}

type Response struct {
	Status        int               `json:"status"`
	Headers       map[string]string `json:"headers"`
	Body          string            `json:"body"`
	BodyTruncated bool              `json:"bodyTruncated"`
	BodyEncoding  string            `json:"bodyEncoding,omitempty"`
}

type Event struct {
	ID         string    `json:"id"`
	Timestamp  string    `json:"timestamp"`
	Node       string    `json:"node"`
	Src        Endpoint  `json:"src"`
	Dst        Endpoint  `json:"dst"`
	Protocol   string    `json:"protocol"`
	Request    *Request  `json:"request"`
	Response   *Response `json:"response"`
	DurationMs float64   `json:"durationMs"`
	// ViaThread is the id of the inbound journey-tagged event that the same
	// kernel thread was serving, alone, when it wrote this outbound request. It
	// is an exact link (see forward.go); empty when the thread rule does not hold.
	ViaThread string `json:"viaThread,omitempty"`

	// outbound is true when the capturing process wrote the request (it was the
	// client). Derived from the syscall direction, so it holds even when the
	// socket tuple could not be resolved. Not part of the wire format.
	outbound bool
	// reqID is the id pre-assigned when the request was parsed (so a child call
	// can name it before this event is emitted); reqTID is the thread that
	// completed the request. Neither is part of the wire format.
	reqID  string
	reqTID uint32
}
