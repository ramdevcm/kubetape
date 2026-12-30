package main

import (
	"net/http"
	"regexp"
	"sort"
)

// maxEdgePaths caps how many distinct paths are reported per edge.
const maxEdgePaths = 10

// podHashSuffix matches the trailing ReplicaSet/pod identifiers Kubernetes
// appends to pod names, so a Deployment's pods collapse to one workload node:
//
//	accounting-service-b5655dc8d-dhj3q -> accounting-service   (Deployment)
//	web-0                              -> web                   (StatefulSet)
//
// It strips a "-<rshash>-<podhash>" pair, or a single "-<hash>", or "-<ordinal>".
var (
	rsPodSuffix   = regexp.MustCompile(`-[a-z0-9]{6,10}-[a-z0-9]{5}$`) // Deployment
	singleHashSfx = regexp.MustCompile(`-[a-z0-9]{5,10}$`)             // ReplicaSet/DaemonSet
	ordinalSuffix = regexp.MustCompile(`-\d+$`)                        // StatefulSet
)

// workloadName collapses a pod name to its owning workload name.
func workloadName(pod string) string {
	if pod == "" {
		return ""
	}
	if m := rsPodSuffix.ReplaceAllString(pod, ""); m != pod {
		return m
	}
	if m := ordinalSuffix.ReplaceAllString(pod, ""); m != pod {
		return m
	}
	if m := singleHashSfx.ReplaceAllString(pod, ""); m != pod {
		return m
	}
	return pod
}

// MapNode is a service in the topology.
type MapNode struct {
	ID        string `json:"id"`
	Pod       string `json:"pod"`
	Namespace string `json:"namespace"`
}

// MapEdge is an observed src -> dst call aggregation. Latency is reported as
// percentiles (p50/p95), not a sum/avg, so one hung/long-poll connection does
// not distort the number. MaxMs surfaces the worst outlier separately.
type MapEdge struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Count   int      `json:"count"`
	Errors  int      `json:"errors"`
	P50Ms   float64  `json:"p50Ms"`
	P95Ms   float64  `json:"p95Ms"`
	MaxMs   float64  `json:"maxMs"`
	Methods []string `json:"methods"`
	Paths   []string `json:"paths"`
}

// ServiceMap is the payload for GET /api/map.
type ServiceMap struct {
	Nodes []MapNode `json:"nodes"`
	Edges []MapEdge `json:"edges"`
}

// endpointID resolves an endpoint to its node id per CONTRACT.md.
// With a pod: "<namespace>/<pod>". Otherwise "<namespace|->/<ip|unknown>".
func endpointID(ep Endpoint) (id, pod, ns string) {
	ns = ep.Namespace
	if ep.Pod != "" {
		if ns == "" {
			ns = "-"
		}
		wl := workloadName(ep.Pod)
		return ns + "/" + wl, wl, ep.Namespace
	}
	// No resolved pod: an IP that matched no pod/svc/node is an off-cluster
	// client or load-balancer ENI — label it "external" rather than a bare IP.
	nsPart := ep.Namespace
	ipPart := ep.IP
	if ipPart == "" {
		ipPart = "unknown"
		if nsPart == "" {
			nsPart = "-"
		}
	} else if nsPart == "" {
		nsPart = "external"
	}
	return nsPart + "/" + ipPart, ipPart, ep.Namespace
}

type edgeAgg struct {
	edge    MapEdge
	durs    []float64 // per-call durations, for percentiles
	methods map[string]struct{}
	paths   map[string]struct{}
}

// buildMap aggregates events into a service map (nodes + edges).
func buildMap(events []*Event) ServiceMap {
	nodes := make(map[string]MapNode)
	edges := make(map[string]*edgeAgg)

	for _, e := range events {
		if e == nil {
			continue
		}
		fromID, fromPod, fromNS := endpointID(e.Src)
		toID, toPod, toNS := endpointID(e.Dst)

		// Skip intra-workload self-calls (replica-to-replica chatter) — they add
		// noise loops to the map without conveying a dependency.
		if fromID == toID {
			continue
		}

		if _, ok := nodes[fromID]; !ok {
			nodes[fromID] = MapNode{ID: fromID, Pod: fromPod, Namespace: fromNS}
		}
		if _, ok := nodes[toID]; !ok {
			nodes[toID] = MapNode{ID: toID, Pod: toPod, Namespace: toNS}
		}

		key := fromID + "\x00" + toID
		agg := edges[key]
		if agg == nil {
			agg = &edgeAgg{
				edge:    MapEdge{From: fromID, To: toID},
				methods: make(map[string]struct{}),
				paths:   make(map[string]struct{}),
			}
			edges[key] = agg
		}
		agg.edge.Count++
		agg.durs = append(agg.durs, e.DurationMs)
		if e.Response != nil && e.Response.Status >= 500 {
			agg.edge.Errors++
		}
		if e.Request != nil {
			if e.Request.Method != "" {
				agg.methods[e.Request.Method] = struct{}{}
			}
			if e.Request.Path != "" {
				agg.paths[e.Request.Path] = struct{}{}
			}
		}
	}

	out := ServiceMap{
		Nodes: make([]MapNode, 0, len(nodes)),
		Edges: make([]MapEdge, 0, len(edges)),
	}
	for _, n := range nodes {
		out.Nodes = append(out.Nodes, n)
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })

	for _, agg := range edges {
		ed := agg.edge
		if len(agg.durs) > 0 {
			sort.Float64s(agg.durs)
			ed.P50Ms = percentile(agg.durs, 0.50)
			ed.P95Ms = percentile(agg.durs, 0.95)
			ed.MaxMs = agg.durs[len(agg.durs)-1]
		}
		ed.Methods = sortedKeys(agg.methods, 0)
		ed.Paths = sortedKeys(agg.paths, maxEdgePaths)
		out.Edges = append(out.Edges, ed)
	}
	sort.Slice(out.Edges, func(i, j int) bool {
		if out.Edges[i].From != out.Edges[j].From {
			return out.Edges[i].From < out.Edges[j].From
		}
		return out.Edges[i].To < out.Edges[j].To
	})

	return out
}

// percentile returns the p-th percentile (0..1) of a pre-sorted slice using
// nearest-rank. Empty slice returns 0.
func percentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	rank := int(p*float64(n-1) + 0.5)
	if rank < 0 {
		rank = 0
	}
	if rank >= n {
		rank = n - 1
	}
	return sorted[rank]
}

// sortedKeys returns sorted map keys, capped to limit (0 = no cap).
func sortedKeys(m map[string]struct{}, limit int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	return keys
}

// GET /api/map — nodes + edges aggregated over the ring buffer.
func (s *server) handleMap(w http.ResponseWriter, r *http.Request) {
	events := s.store.Entries(ringSize)
	writeJSON(w, buildMap(events))
}
