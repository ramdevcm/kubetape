package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// EventQuery is the parsed set of filters for a ClickHouse read. Zero value =
// no constraints. Times are inclusive bounds; either may be zero (unbounded).
type EventQuery struct {
	Since, Until time.Time
	Method       string
	Status       int // 0 = any; >=100 exact; 4 or 5 = whole class (4xx/5xx)
	Path         string
	Namespace    string // matches src OR dst
	Src, Dst     string // substring over pod/ip
	Journey      string // exact journey id (header value)
	// TaggedOnly keeps events that belong to some journey; NotJourney drops one
	// journey's events; DstNamespaces restricts to calls served in those namespaces.
	// Together they fetch the other journeys' steps that could contain a call.
	TaggedOnly    bool
	NotJourney    string
	DstNamespaces []string
	Limit         int
}

// buildWhere renders the query into a WHERE clause + positional args. Uses
// parameter binding for all user values to avoid injection.
func (q EventQuery) buildWhere() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, val any) { conds = append(conds, cond); args = append(args, val) }

	if !q.Since.IsZero() {
		add("ts >= ?", q.Since)
	}
	if !q.Until.IsZero() {
		add("ts <= ?", q.Until)
	}
	if q.Method != "" {
		add("upper(method) = ?", strings.ToUpper(q.Method))
	}
	switch {
	case q.Status >= 100:
		add("status = ?", uint16(q.Status))
	case q.Status == 4 || q.Status == 5:
		add("status >= ? AND status < ?", 0) // placeholder, replaced below
		// undo the generic add; handle class range explicitly
		conds[len(conds)-1] = fmt.Sprintf("status >= %d AND status < %d", q.Status*100, q.Status*100+100)
		args = args[:len(args)-1]
	}
	if q.Path != "" {
		add("position(path, ?) > 0", q.Path)
	}
	if q.Namespace != "" {
		add("(src_ns = ? OR dst_ns = ?)", q.Namespace)
		args = append(args, q.Namespace) // second bind for the same value
	}
	if q.Src != "" {
		add("(position(src_pod, ?) > 0 OR position(src_ip, ?) > 0)", q.Src)
		args = append(args, q.Src)
	}
	if q.Dst != "" {
		add("(position(dst_pod, ?) > 0 OR position(dst_ip, ?) > 0)", q.Dst)
		args = append(args, q.Dst)
	}
	if q.Journey != "" {
		add("journey = ?", q.Journey)
	}
	if q.TaggedOnly {
		conds = append(conds, "journey != ''")
	}
	if q.NotJourney != "" {
		add("journey != ?", q.NotJourney)
	}
	if len(q.DstNamespaces) > 0 {
		add("has(?, dst_ns)", q.DstNamespaces)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// QueryEvents reads matching events from ClickHouse, newest first.
// QueryFlows reads persisted TCP flows matching a src/dst IP filter, newest
// first. Used by the Network tab so a connection's handshake is findable even
// after it aged out of the in-memory ring. Empty filters => most recent flows.
func (s *CHSink) QueryFlows(ctx context.Context, srcIP, dstIP string, limit int) ([]ConnFlow, error) {
	if s == nil {
		return nil, fmt.Errorf("clickhouse disabled")
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var conds []string
	var args []any
	if srcIP != "" {
		conds = append(conds, "(src_ip = ? OR dst_ip = ?)")
		args = append(args, srcIP, srcIP)
	}
	if dstIP != "" {
		conds = append(conds, "(dst_ip = ? OR src_ip = ?)")
		args = append(args, dstIP, dstIP)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	sql := `SELECT node,src_ip,src_port,dst_ip,dst_port,state,handshake_ms,accept_ms,complete,packets,bytes_c2s,bytes_s2c,timeline
	        FROM flows` + where + " ORDER BY ts DESC LIMIT " + strconv.Itoa(limit)
	rows, err := s.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ConnFlow
	for rows.Next() {
		var (
			node, sip, dip, state, tl string
			sport, dport              uint16
			hs, acc                   float32
			complete                  bool
			packets, b2s, s2c         uint32
		)
		if err := rows.Scan(&node, &sip, &sport, &dip, &dport, &state, &hs, &acc,
			&complete, &packets, &b2s, &s2c, &tl); err != nil {
			return nil, err
		}
		f := ConnFlow{
			Node:  node,
			Src:   Endpoint{IP: sip, Port: int(sport)},
			Dst:   Endpoint{IP: dip, Port: int(dport)},
			State: state, HandshakeMs: float64(hs), AcceptMs: float64(acc),
			Complete: complete, Packets: int(packets),
			BytesCliToSrv: b2s, BytesSrvToCli: s2c,
		}
		_ = json.Unmarshal([]byte(tl), &f.Timeline) // best-effort
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *CHSink) QueryEvents(ctx context.Context, q EventQuery) ([]*Event, error) {
	if s == nil {
		return nil, fmt.Errorf("clickhouse disabled")
	}
	limit := q.Limit
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	where, args := q.buildWhere()
	sql := `SELECT ts_us,id,node,src_ns,src_pod,src_ip,src_port,dst_ns,dst_pod,dst_ip,dst_port,
	        protocol,method,path,status,duration_ms,req_headers,req_body,resp_headers,resp_body,journey
	        FROM events` + where + " ORDER BY ts DESC LIMIT " + strconv.Itoa(limit)

	rows, err := s.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Event
	for rows.Next() {
		var (
			ts                             time.Time
			id, node                       string
			sns, spod, sip, dns, dpod, dip string
			sport, dport, status           uint16
			proto, method, path            string
			dur                            float32
			reqH, reqB, respH, respB       string
			journey                        string
		)
		if err := rows.Scan(&ts, &id, &node, &sns, &spod, &sip, &sport,
			&dns, &dpod, &dip, &dport, &proto, &method, &path, &status, &dur,
			&reqH, &reqB, &respH, &respB, &journey); err != nil {
			return nil, err
		}
		out = append(out, &Event{
			ID: id, Timestamp: ts.UTC().Format(time.RFC3339Nano), Node: node,
			Src:      Endpoint{Namespace: sns, Pod: spod, IP: sip, Port: int(sport)},
			Dst:      Endpoint{Namespace: dns, Pod: dpod, IP: dip, Port: int(dport)},
			Protocol: proto, DurationMs: float64(dur), Journey: journey,
			Request:  &Request{Method: method, Path: path, Headers: parseHeaders(reqH), Body: reqB},
			Response: &Response{Status: int(status), Headers: parseHeaders(respH), Body: respB},
		})
	}
	return out, rows.Err()
}

// QueryJourneys lists journeys persisted since t, most recently active first.
func (s *CHSink) QueryJourneys(ctx context.Context, since time.Time) ([]JourneySummary, error) {
	if s == nil {
		return nil, fmt.Errorf("clickhouse disabled")
	}
	rows, err := s.conn.Query(ctx, `
SELECT journey, count(), countIf(status >= 500), min(ts), max(ts),
       arrayDistinct(arrayFlatten(groupArray([concat(src_ns,'/',src_pod), concat(dst_ns,'/',dst_pod)])))
FROM events WHERE journey != '' AND ts >= ?
GROUP BY journey ORDER BY max(ts) DESC LIMIT 500`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JourneySummary
	for rows.Next() {
		var (
			id          string
			n, errs     uint64
			first, last time.Time
			pods        []string
		)
		if err := rows.Scan(&id, &n, &errs, &first, &last, &pods); err != nil {
			return nil, err
		}
		js := JourneySummary{ID: id, Steps: int(n), Errors: int(errs),
			FirstTs: first.UTC().Format(time.RFC3339Nano), LastTs: last.UTC().Format(time.RFC3339Nano),
			SpanMs: float64(last.Sub(first)) / float64(time.Millisecond)}
		seen := map[string]struct{}{}
		for _, p := range pods {
			ns, pod, _ := strings.Cut(p, "/")
			wid := workloadID(Endpoint{Namespace: ns, Pod: pod})
			if _, ok := seen[wid]; !ok {
				seen[wid] = struct{}{}
				js.Services = append(js.Services, wid)
			}
		}
		out = append(out, js)
	}
	return out, rows.Err()
}

// QueryUntagged returns untagged events made from any of the namespaces within
// [from, to], for containment attribution of a journey read from history.
func (s *CHSink) QueryUntagged(ctx context.Context, namespaces map[string]struct{}, from, to time.Time) ([]*Event, error) {
	if s == nil || len(namespaces) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(namespaces))
	for ns := range namespaces {
		keys = append(keys, ns)
	}
	rows, err := s.conn.Query(ctx, `
SELECT ts_us,id,node,src_ns,src_pod,src_ip,src_port,dst_ns,dst_pod,dst_ip,dst_port,
       protocol,method,path,status,duration_ms,req_headers,req_body,resp_headers,resp_body,via_thread
FROM events
WHERE journey = '' AND ts >= ? AND ts <= ? AND has(?, src_ns)
ORDER BY ts ASC LIMIT ?`, from, to, keys, maxJourneySteps)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		var (
			ts                             time.Time
			id, node                       string
			sns, spod, sip, dns, dpod, dip string
			sport, dport, status           uint16
			proto, method, path            string
			dur                            float32
			reqH, reqB, respH, respB       string
			via                            string
		)
		if err := rows.Scan(&ts, &id, &node, &sns, &spod, &sip, &sport,
			&dns, &dpod, &dip, &dport, &proto, &method, &path, &status, &dur,
			&reqH, &reqB, &respH, &respB, &via); err != nil {
			return nil, err
		}
		out = append(out, &Event{
			ID: id, Timestamp: ts.UTC().Format(time.RFC3339Nano), Node: node,
			Src:      Endpoint{Namespace: sns, Pod: spod, IP: sip, Port: int(sport)},
			Dst:      Endpoint{Namespace: dns, Pod: dpod, IP: dip, Port: int(dport)},
			Protocol: proto, DurationMs: float64(dur), ViaThread: via,
			Request:  &Request{Method: method, Path: path, Headers: parseHeaders(reqH), Body: reqB},
			Response: &Response{Status: int(status), Headers: parseHeaders(respH), Body: respB},
		})
	}
	return out, rows.Err()
}
