package main

import (
	"context"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// CHSink persists events to ClickHouse in batches. It is optional: if
// KUBETAPE_CH_ADDR is unset the sink is disabled and tox runs memory-only.
//
// Events flow through a buffered channel; a single writer goroutine flushes on
// whichever comes first — flushRows accumulated or flushEvery elapsed — so
// ClickHouse always receives large batched inserts, never row-at-a-time.
type CHSink struct {
	conn        driver.Conn
	ch          chan *Event
	flowCh      chan *ConnFlow
	flushRows   int
	flushT      time.Duration
	dropped     int
	flowDropped int
}

func chEnabled() bool { return os.Getenv("KUBETAPE_CH_ADDR") != "" }

// maxCHBody caps body bytes persisted to ClickHouse. A batch of N events each
// holding two 64KB bodies is a multi-hundred-MB allocation once the driver
// copies + LZ4-compresses it — the OOM cause. The stored body is for
// inspection/history; a few KB is plenty. Live/full bodies still flow over WS.
const maxCHBody = 8 * 1024

// journeyBody keeps the full body for journey-tagged events: a journey exists
// to be replayed, and a truncated body is not the contract. Untagged traffic
// keeps the 8KB inspection cap. Agents already cap bodies at 64KB.
func journeyBody(e *Event, b string) string {
	if e.Journey != "" {
		return b
	}
	return capBody(b)
}

func capBody(b string) string {
	if len(b) > maxCHBody {
		return b[:maxCHBody] + "…[truncated]"
	}
	return b
}

func intEnv(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// NewCHSink connects, ensures the schema, and starts the writer goroutine.
// Returns nil (disabled) when KUBETAPE_CH_ADDR is empty or connect fails —
// persistence is best-effort and never blocks the live path.
func NewCHSink(ctx context.Context) *CHSink {
	addr := os.Getenv("KUBETAPE_CH_ADDR")
	if addr == "" {
		return nil
	}
	db := getenv("KUBETAPE_CH_DB", "kubetape")
	opts := func(database string) *clickhouse.Options {
		return &clickhouse.Options{
			Addr: []string{addr},
			Auth: clickhouse.Auth{
				Database: database,
				Username: getenv("KUBETAPE_CH_USER", "default"),
				Password: os.Getenv("KUBETAPE_CH_PASSWORD"),
			},
			Compression:     &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
			MaxOpenConns:    4,
			MaxIdleConns:    2,
			BlockBufferSize: 4,
			DialTimeout:     5 * time.Second,
		}
	}

	// Bootstrap against the always-present "default" DB to create ours + schema,
	// since pinning a not-yet-existing database at connect time fails the ping.
	boot, err := clickhouse.Open(opts("default"))
	if err != nil {
		log.Printf("clickhouse: open failed (%v); persistence disabled", err)
		return nil
	}
	if err := boot.Ping(ctx); err != nil {
		log.Printf("clickhouse: ping failed (%v); persistence disabled", err)
		return nil
	}
	if err := ensureSchema(ctx, boot, db); err != nil {
		boot.Close()
		log.Printf("clickhouse: schema init failed (%v); persistence disabled", err)
		return nil
	}
	boot.Close()

	// Reconnect pinned to our database for inserts.
	conn, err := clickhouse.Open(opts(db))
	if err != nil {
		log.Printf("clickhouse: reopen failed (%v); persistence disabled", err)
		return nil
	}

	s := &CHSink{
		conn: conn,
		// Bounded small: each *Event can carry up to ~256KB of bodies, so a deep
		// channel is a memory bomb if inserts briefly lag (8192*256KB ≈ 2GB ->
		// OOM). Keep it near the batch size; overflow is dropped, not buffered.
		ch:        make(chan *Event, 2048),
		flowCh:    make(chan *ConnFlow, 2048),
		flushRows: intEnv("KUBETAPE_CH_BATCH", 200),
		flushT:    time.Duration(intEnv("KUBETAPE_CH_FLUSH_MS", 1000)) * time.Millisecond,
	}
	go s.run(ctx)
	go s.runFlows(ctx)
	log.Printf("clickhouse: persisting to %s/%s (batch=%d flush=%s)", addr, db, s.flushRows, s.flushT)
	return s
}

// Enqueue hands an event to the writer. Non-blocking: if the buffer is full the
// event is dropped (counted) so ingest latency is never affected.
func (s *CHSink) Enqueue(e *Event) {
	if s == nil {
		return
	}
	select {
	case s.ch <- e:
	default:
		s.dropped++
		if s.dropped%1000 == 1 {
			log.Printf("clickhouse: buffer full, dropped %d events (persistence lag)", s.dropped)
		}
	}
}

func (s *CHSink) run(ctx context.Context) {
	ticker := time.NewTicker(s.flushT)
	defer ticker.Stop()
	batch := make([]*Event, 0, s.flushRows)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.write(ctx, batch); err != nil {
			log.Printf("clickhouse: batch insert failed (%d rows): %v", len(batch), err)
			// Back off on error so a broken CH connection can't spin the CPU by
			// failing inserts back-to-back as the channel keeps delivering.
			time.Sleep(2 * time.Second)
		}
		batch = batch[:0]
	}

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case e := <-s.ch:
			batch = append(batch, e)
			if len(batch) >= s.flushRows {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (s *CHSink) write(ctx context.Context, events []*Event) error {
	b, err := s.conn.PrepareBatch(ctx, `INSERT INTO events (ts, ts_us, id, node,
		src_ns, src_pod, src_ip, src_port, dst_ns, dst_pod, dst_ip, dst_port,
		protocol, method, path, status, duration_ms, req_headers, req_body, resp_headers, resp_body, journey, via_thread)`)
	if err != nil {
		return err
	}
	for _, e := range events {
		ts, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
		if ts.IsZero() {
			ts = time.Now()
		}
		var req Request
		if e.Request != nil {
			req = *e.Request
		}
		var resp Response
		if e.Response != nil {
			resp = *e.Response
		}
		if err := b.Append(
			ts, ts, e.ID, e.Node,
			e.Src.Namespace, e.Src.Pod, e.Src.IP, uint16(e.Src.Port),
			e.Dst.Namespace, e.Dst.Pod, e.Dst.IP, uint16(e.Dst.Port),
			e.Protocol, req.Method, req.Path, uint16(resp.Status), float32(e.DurationMs),
			headersJSON(req.Headers), journeyBody(e, req.Body),
			headersJSON(resp.Headers), journeyBody(e, resp.Body),
			e.Journey, e.ViaThread,
		); err != nil {
			return err
		}
	}
	return b.Send()
}

// EnqueueFlow hands a flow to the batched writer. Non-blocking: drops (counted)
// when the buffer is full, so ingest is never blocked and we never spawn an
// unbounded number of goroutines under a flood of connections.
func (s *CHSink) EnqueueFlow(f *ConnFlow) {
	if s == nil {
		return
	}
	select {
	case s.flowCh <- f:
	default:
		s.flowDropped++
		if s.flowDropped%1000 == 1 {
			log.Printf("clickhouse: flow buffer full, dropped %d flows", s.flowDropped)
		}
	}
}

// runFlows is the single writer goroutine for flows: batches on flushRows or
// flushT, whichever first. One goroutine total, not one per flow.
func (s *CHSink) runFlows(ctx context.Context) {
	ticker := time.NewTicker(s.flushT)
	defer ticker.Stop()
	batch := make([]*ConnFlow, 0, s.flushRows)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.writeFlows(ctx, batch); err != nil {
			log.Printf("clickhouse: flow batch insert failed (%d rows): %v", len(batch), err)
		}
		batch = batch[:0]
	}
	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case f := <-s.flowCh:
			batch = append(batch, f)
			if len(batch) >= s.flushRows {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (s *CHSink) writeFlows(ctx context.Context, flows []*ConnFlow) error {
	b, err := s.conn.PrepareBatch(ctx, `INSERT INTO flows`)
	if err != nil {
		return err
	}
	for _, f := range flows {
		tlJSON := "[]"
		if bs, err := jsonMarshal(f.Timeline); err == nil {
			tlJSON = string(bs)
		}
		if err := b.Append(
			time.Now(), f.Node, f.Src.IP, uint16(f.Src.Port), f.Dst.IP, uint16(f.Dst.Port),
			f.State, float32(f.HandshakeMs), float32(f.AcceptMs), f.Complete,
			uint32(f.Packets), f.BytesCliToSrv, f.BytesSrvToCli, tlJSON,
		); err != nil {
			return err
		}
	}
	return b.Send()
}

func ensureSchema(ctx context.Context, conn driver.Conn, db string) error {
	if err := conn.Exec(ctx, `CREATE DATABASE IF NOT EXISTS `+db); err != nil {
		return err
	}
	ttlDays := intEnv("KUBETAPE_CH_TTL_DAYS", 7)
	if err := conn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS `+db+`.events (
  ts            DateTime64(3),
  ts_us         DateTime64(6),
  id            String,
  node          LowCardinality(String),
  src_ns        LowCardinality(String),
  src_pod       String,
  src_ip        String,
  src_port      UInt16,
  dst_ns        LowCardinality(String),
  dst_pod       String,
  dst_ip        String,
  dst_port      UInt16,
  protocol      LowCardinality(String),
  method        LowCardinality(String),
  path          String,
  status        UInt16,
  duration_ms   Float32,
  req_headers   String CODEC(ZSTD(3)),
  req_body      String CODEC(ZSTD(3)),
  resp_headers  String CODEC(ZSTD(3)),
  resp_body     String CODEC(ZSTD(3)),
  journey       String,
  via_thread    String
) ENGINE = MergeTree
ORDER BY (dst_ns, dst_pod, ts)
TTL toDateTime(ts) + INTERVAL `+strconv.Itoa(ttlDays)+` DAY
SETTINGS index_granularity = 8192`); err != nil {
		return err
	}
	// Tables created before journeys existed: add the column in place.
	if err := conn.Exec(ctx, `ALTER TABLE `+db+`.events ADD COLUMN IF NOT EXISTS journey String`); err != nil {
		return err
	}
	if err := conn.Exec(ctx, `ALTER TABLE `+db+`.events ADD COLUMN IF NOT EXISTS via_thread String`); err != nil {
		return err
	}
	// Journeys order steps that are microseconds apart and ms precision loses
	// that. ts is in the sort key, so its type cannot change in place: carry a
	// second, non-key column. Old rows default to their ms timestamp.
	if err := conn.Exec(ctx, `ALTER TABLE `+db+`.events ADD COLUMN IF NOT EXISTS ts_us DateTime64(6) DEFAULT ts`); err != nil {
		return err
	}
	// TCP connection flows (packet engine): handshake timing + timeline.
	return conn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS `+db+`.flows (
  ts            DateTime64(3),
  node          LowCardinality(String),
  src_ip        String,
  src_port      UInt16,
  dst_ip        String,
  dst_port      UInt16,
  state         LowCardinality(String),
  handshake_ms  Float32,
  accept_ms     Float32,
  complete      UInt8,
  packets       UInt32,
  bytes_c2s     UInt32,
  bytes_s2c     UInt32,
  timeline      String CODEC(ZSTD(3))
) ENGINE = MergeTree
ORDER BY (dst_ip, dst_port, ts)
TTL toDateTime(ts) + INTERVAL `+strconv.Itoa(flowTTLDays(ttlDays))+` DAY
SETTINGS index_granularity = 8192`)
}

// flowTTLDays keeps flows for a shorter window than events — they are far
// higher-volume and lower long-term value. Capped at 2 days (or the event TTL
// if that is somehow smaller).
func flowTTLDays(eventTTL int) int {
	if eventTTL < 2 {
		return eventTTL
	}
	return 2
}
