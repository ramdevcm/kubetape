package main

// Pure-Go HTTP/1.1 reassembly + parsing. No eBPF, no OS specifics — fully unit
// testable on any platform. The loader feeds captured byte chunks in here; this
// code stitches per-connection streams, extracts complete HTTP messages, and
// pairs each response with its request into a wire Event.

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const maxBody = 64 * 1024         // 64KB per CONTRACT.md
const maxBuffer = 2 * 1024 * 1024 // cap per-direction reassembly buffer (resync guard)

// Direction of a captured chunk, matching the C enum.
const (
	DirIngress = 0 // bytes read() off the socket
	DirEgress  = 1 // bytes written() to the socket
)

// pendingReq is a parsed request awaiting its response.
type pendingReq struct {
	req *Request
	at  time.Time
	dir int // direction the request bytes arrived on: DirIngress => we are the server
	// Set by OnRequest. id is the event id the exchange will carry; via is the
	// event id of the inbound request this thread was serving when it wrote this
	// outbound request ("" when the thread link does not hold). tid is the thread
	// that completed the request.
	id, via string
	tid     uint32
}

// Conn reassembles one logical connection (identified by pid+fd upstream).
// A connection carries requests in one direction and responses in the other;
// we don't assume client vs server role, we just classify each message as it
// completes and pair responses to the oldest outstanding request (FIFO, which
// matches HTTP/1.1 request ordering on a keep-alive connection).
type Conn struct {
	bufs    [2][]byte // indexed by direction
	pending []pendingReq
	now     func() time.Time

	// Stream-offset tracking (FeedAt). expect[d] is the offset the next chunk in
	// direction d must carry; resync[d] means bytes were lost and the buffer must
	// skip forward to the next message start before parsing again.
	expect   [2]uint64
	resync   [2]bool
	seen     [2]bool
	gaps     uint64    // number of gaps/resets seen on this connection
	LastSeen time.Time // time of the last Feed/FeedAt, for idle sweeping
	// TID is the kernel thread id that moved the bytes being fed. The caller sets
	// it before each Feed/FeedAt; a request is attributed to the thread whose
	// chunk completed it.
	TID uint32
	// OnRequest, when set, is called the moment a request is parsed — before
	// its response arrives. The forward policy uses it to open a process's
	// tagged window early enough to catch the downstream calls it causes.
	// It returns the id the event for this exchange should carry and, for an
	// outbound request, the id of the inbound request the same thread was serving.
	OnRequest func(req *Request, dir int, tid uint32) (id, via string)
}

func NewConn() *Conn { return &Conn{now: time.Now, LastSeen: time.Now()} }

// Gaps returns how many times this connection's stream was reset after lost bytes.
func (c *Conn) Gaps() uint64 { return c.gaps }

// FeedAt is Feed with the kernel-side stream offset of data[0]. Offsets count
// every byte the process moved on the connection in that direction, captured or
// not, so a chunk whose offset is not the expected one means bytes were lost
// (ring buffer full, per-call caps, read fault, lost close marker) or that the
// fd now belongs to a new connection (offset 0). Either way the half-parsed
// state is untrustworthy: a lost body tail would otherwise swallow the start of
// the next response and shift every later response onto the wrong request.
func (c *Conn) FeedAt(dir int, off uint64, data []byte) []Event {
	if dir != DirIngress && dir != DirEgress {
		return nil
	}
	if !c.seen[dir] {
		// First chunk we see in this direction (new Conn, e.g. rebuilt after the
		// idle sweep, or the other direction of a half-seeded one): adopt the
		// kernel's offset instead of reporting a gap.
		c.SeedOffset(dir, off)
	}
	if off != c.expect[dir] {
		c.reset(dir, off == 0)
	}
	c.expect[dir] = off + uint64(len(data))
	return c.Feed(dir, data)
}

// SeedOffset adopts off as the expected stream offset for dir without counting
// a gap. A Conn created mid-stream (after an idle sweep dropped the old one)
// starts at the kernel's current offset, not at zero. A non-zero seed means the
// first bytes may sit mid-message, so parsing skips to the next message start.
func (c *Conn) SeedOffset(dir int, off uint64) {
	if dir != DirIngress && dir != DirEgress {
		return
	}
	c.seen[dir] = true
	c.expect[dir] = off
	c.resync[dir] = off != 0
}

// reset drops parser state after a gap. fresh means the stream restarted at
// offset 0 (new connection on a reused fd): everything is cleared and parsing
// starts at the first byte. Otherwise bytes were lost mid-stream: pending
// requests are dropped (their responses may be the lost ones, and pairing the
// survivors would mis-attribute them) and the direction skips forward to the
// next message start.
func (c *Conn) reset(dir int, fresh bool) {
	c.gaps++
	gapResets.Add(1)
	c.pending = nil
	c.bufs[dir] = nil
	if fresh {
		other := 1 - dir
		c.bufs[other] = nil
		c.expect[other] = 0
		c.resync = [2]bool{}
		return
	}
	c.resync[dir] = true
}

// messageStart returns the index of the first plausible HTTP message start in
// buf (a response line "HTTP/1." or a request line "METHOD /"), or -1.
func messageStart(buf []byte) int {
	for i := 0; i < len(buf); i++ {
		switch buf[i] {
		case 'H', 'G', 'P', 'D', 'O':
		default:
			continue
		}
		rest := buf[i:]
		if bytes.HasPrefix(rest, []byte("HTTP/1.")) {
			return i
		}
		for _, m := range []string{"GET /", "POST /", "PUT /", "HEAD /", "DELETE /", "PATCH /", "OPTIONS /"} {
			if bytes.HasPrefix(rest, []byte(m)) {
				return i
			}
		}
	}
	return -1
}

// resyncBuf discards bytes up to the next message start. With no start in sight
// it keeps only a short tail (a start may straddle the next chunk).
func (c *Conn) resyncBuf(dir int) {
	buf := c.bufs[dir]
	if i := messageStart(buf); i >= 0 {
		c.bufs[dir] = buf[i:]
		c.resync[dir] = false
		return
	}
	const keep = 8
	if len(buf) > keep {
		c.bufs[dir] = buf[len(buf)-keep:]
	}
}

// Feed appends a captured chunk and drains any complete messages, returning
// zero or more finished request/response Events (id/node filled by the caller).
func (c *Conn) Feed(dir int, data []byte) []Event {
	if dir != DirIngress && dir != DirEgress {
		return nil
	}
	c.LastSeen = c.now()
	c.bufs[dir] = append(c.bufs[dir], data...)
	if c.resync[dir] {
		c.resyncBuf(dir)
		if c.resync[dir] {
			return nil // still no message start in sight: nothing to parse yet
		}
	}
	return c.drain(dir)
}

func (c *Conn) drain(dir int) []Event {
	var out []Event
	for {
		buf := c.bufs[dir]
		if len(buf) == 0 {
			return out
		}

		if isResponseStart(buf) {
			resp, n, err := parseResponse(buf)
			if err != nil {
				c.handleErr(dir, buf, err)
				return out
			}
			c.bufs[dir] = buf[n:]
			if ev, ok := c.pairResponse(resp); ok {
				out = append(out, ev)
			}
			continue
		}

		req, n, err := parseRequest(buf)
		if err != nil {
			c.handleErr(dir, buf, err)
			return out
		}
		c.bufs[dir] = buf[n:]
		pr := pendingReq{req: req, at: c.now(), dir: dir, tid: c.TID}
		if c.OnRequest != nil {
			pr.id, pr.via = c.OnRequest(req, dir, c.TID)
		}
		c.pending = append(c.pending, pr)
	}
}

// handleErr decides, on a parse failure, whether to keep buffering (the message
// is still arriving) or drop the buffer to resync. A parse error only means
// "malformed" once the full header block has arrived and the body (if any) is
// complete; before that it means "need more bytes". A hard cap prevents a
// non-HTTP stream from growing the buffer without bound.
func (c *Conn) handleErr(dir int, buf []byte, err error) {
	headerComplete := bytes.Contains(buf, []byte("\r\n\r\n"))
	if isIncomplete(err) || !headerComplete {
		if len(buf) > maxBuffer {
			c.bufs[dir] = nil // runaway / non-HTTP — give up and resync
		}
		return // wait for more bytes
	}
	c.bufs[dir] = nil // headers complete but unparseable — malformed, resync
}

// maxPendingAge bounds how long a request may wait for its response before we
// treat it as an unpaired/lost request (dropped response, or a long-poll /
// hung connection). Without this, on a keep-alive connection a missed response
// causes a LATER response to pair with a STALE request, yielding bogus multi-
// minute "latencies" (the /health showing 27 min bug). Requests older than this
// are evicted, never reported as latency.
const maxPendingAge = 30 * time.Second

// pairResponse matches a completed response with the oldest pending request,
// after discarding pending requests too old to be a real pairing.
func (c *Conn) pairResponse(resp *Response) (Event, bool) {
	now := c.now()
	// drop stale unpaired requests from the front of the queue
	for len(c.pending) > 0 && now.Sub(c.pending[0].at) > maxPendingAge {
		c.pending = c.pending[1:]
	}
	if len(c.pending) == 0 {
		return Event{}, false // orphan response (missed the request) — skip
	}
	pr := c.pending[0]
	c.pending = c.pending[1:]
	dur := float64(now.Sub(pr.at)) / float64(time.Millisecond) // fractional ms: sub-ms hops matter for journeys
	if dur < 0 {
		dur = 0
	}
	return Event{
		Timestamp:  pr.at.UTC().Format(time.RFC3339Nano), // sub-second precision for journey attribution
		Protocol:   "http",
		Request:    pr.req,
		Response:   resp,
		DurationMs: dur,
		outbound:   pr.dir == DirEgress, // we WROTE the request => this process was the client
		reqID:      pr.id,
		reqTID:     pr.tid,
		ViaThread:  pr.via,
	}, true
}

func isResponseStart(b []byte) bool {
	return bytes.HasPrefix(b, []byte("HTTP/"))
}

// countReader tracks how many bytes bufio pulled from the underlying stream, so
// we can compute exactly how many bytes one HTTP message consumed.
type countReader struct {
	r *bytes.Reader
	n int
}

func (cr *countReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += n
	return n, err
}

// parseRequest parses one HTTP request from the front of buf. Returns the
// parsed Request, bytes consumed, and an error. An incomplete-message error
// (see isIncomplete) means "need more bytes", not "malformed".
func parseRequest(buf []byte) (*Request, int, error) {
	cr := &countReader{r: bytes.NewReader(buf)}
	br := bufio.NewReader(cr)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, 0, err
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, 0, err
	}
	consumed := cr.n - br.Buffered()

	body = decompress(req.Header.Get("Content-Encoding"), body)
	headers := flattenHeader(req.Header)
	if req.Host != "" { // net/http hoists Host out of the header map
		headers["Host"] = req.Host
	}
	r := &Request{
		Method:  req.Method,
		Path:    req.URL.RequestURI(),
		Headers: headers,
	}
	setBody(&r.Body, &r.BodyTruncated, &r.BodyEncoding, body)
	return r, consumed, nil
}

// parseResponse parses one HTTP response from the front of buf.
func parseResponse(buf []byte) (*Response, int, error) {
	cr := &countReader{r: bytes.NewReader(buf)}
	br := bufio.NewReader(cr)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return nil, 0, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, 0, err
	}
	consumed := cr.n - br.Buffered()

	body = decompress(resp.Header.Get("Content-Encoding"), body)
	r := &Response{
		Status:  resp.StatusCode,
		Headers: flattenHeader(resp.Header),
	}
	setBody(&r.Body, &r.BodyTruncated, &r.BodyEncoding, body)
	return r, consumed, nil
}

// decompress decodes a captured body per its Content-Encoding so the stored
// payload is human-readable. Falls back to the raw bytes on any error (partial
// capture, unknown codec). br (Brotli) is not decoded — no stdlib support — so
// it stays raw and will surface as base64.
func decompress(enc string, raw []byte) []byte {
	enc = strings.ToLower(strings.TrimSpace(enc))
	switch enc {
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return raw
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, maxBody+1))
		if err != nil || len(out) == 0 {
			return raw
		}
		return out
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			fr := flate.NewReader(bytes.NewReader(raw)) // raw deflate fallback
			out, e2 := io.ReadAll(io.LimitReader(fr, maxBody+1))
			fr.Close()
			if e2 != nil || len(out) == 0 {
				return raw
			}
			return out
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, maxBody+1))
		if err != nil || len(out) == 0 {
			return raw
		}
		return out
	default:
		return raw
	}
}

// sensitiveHeader matches header names whose VALUE is a credential/secret.
// Redaction happens HERE, at capture, so secrets are never sent to tox or
// persisted in ClickHouse — only the header name survives. The UI redacts too
// (defence in depth), but this is the authoritative scrub.
var sensitiveHeader = regexp.MustCompile(`(?i)token|secret|key|password|auth|cookie|credential|signature`)

// keepHeaders lists header names (lower-case) exempt from redaction, from
// KUBETAPE_KEEP_HEADERS. An explicit per-environment opt-in: a replay needs a
// live credential, and on a test cluster with tagged-only forwarding, keeping
// e.g. Authorization for the journeys people deliberately tag is a fair trade.
var keepHeaders = loadKeepHeaders(os.Getenv("KUBETAPE_KEEP_HEADERS"))

func loadKeepHeaders(raw string) map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Split(raw, ",") {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			m[n] = true
		}
	}
	return m
}

func flattenHeader(h http.Header) map[string]string {
	m := make(map[string]string, len(h))
	for k, v := range h {
		if sensitiveHeader.MatchString(k) && !keepHeaders[strings.ToLower(k)] {
			m[k] = "••• redacted"
			continue
		}
		m[k] = strings.Join(v, ", ")
	}
	return m
}

// setBody applies the 64KB truncation rule and UTF-8/base64 encoding rule.
func setBody(body *string, truncated *bool, encoding *string, raw []byte) {
	if len(raw) > maxBody {
		raw = raw[:maxBody]
		*truncated = true
	}
	if utf8.Valid(raw) {
		*body = string(raw)
		return
	}
	*body = base64.StdEncoding.EncodeToString(raw)
	*encoding = "base64"
}

// isIncomplete reports whether err means "message not fully arrived yet".
func isIncomplete(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// bufio returns this when a header line hasn't terminated yet.
	return strings.Contains(err.Error(), "unexpected EOF")
}
