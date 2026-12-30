//go:build linux

package main

// filter.go — scopes capture to selected namespaces/pods so the agent does not
// flood the hub with every connection on the node (docker socket, kube-system,
// its own ingest loop, etc). Configured via env, surfaced as Helm values:
//
//   KUBETAPE_NAMESPACES          include regex OR csv of namespaces (empty = all)
//   KUBETAPE_EXCLUDE_NAMESPACES  csv/regex of namespaces to always drop
//   KUBETAPE_POD_REGEX           include regex matched against pod names
//
// A csv like "shop,payments" is treated as an alternation regex. An event is
// kept when EITHER endpoint (src or dst) matches the include set and NEITHER is
// in the exclude set. Endpoints with no resolved namespace are dropped when an
// include filter is set (they are almost always node/system noise).

import (
	"os"
	"regexp"
	"strings"
)

type captureFilter struct {
	includeNS   *regexp.Regexp // nil = match all
	excludeNS   *regexp.Regexp // nil = exclude none
	podRe       *regexp.Regexp // nil = match all pods
	excludePath *regexp.Regexp // drop requests whose path matches (telemetry/health)
}

func csvToRegexp(v string) *regexp.Regexp {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	// If it looks like a plain csv (no regex metachars), turn into alternation.
	if !strings.ContainsAny(v, `.*+?()[]{}^$|\`) && strings.Contains(v, ",") {
		parts := strings.Split(v, ",")
		for i := range parts {
			parts[i] = "^" + regexp.QuoteMeta(strings.TrimSpace(parts[i])) + "$"
		}
		v = strings.Join(parts, "|")
	} else if !strings.ContainsAny(v, `.*+?()[]{}^$|\`) {
		v = "^" + regexp.QuoteMeta(v) + "$"
	}
	re, err := regexp.Compile(v)
	if err != nil {
		return nil
	}
	return re
}

func newCaptureFilter() *captureFilter {
	return &captureFilter{
		includeNS: csvToRegexp(os.Getenv("KUBETAPE_NAMESPACES")),
		excludeNS: csvToRegexp(os.Getenv("KUBETAPE_EXCLUDE_NAMESPACES")),
		podRe:     csvToRegexp(os.Getenv("KUBETAPE_POD_REGEX")),
		excludePath: csvToRegexp(defaultStr(os.Getenv("KUBETAPE_EXCLUDE_PATHS"),
			`^/ingest|^/metrics|^/healthz|^/livez|^/readyz|^/v1/traces|^/v1/metrics|^/v1/logs|/actuator/health`)),
	}
}

func defaultStr(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

// keep reports whether an event should be forwarded to the hub.
// keepNS applies just the namespace include/exclude rules to a src/dst pair.
// Shared by the L7 keep() and the packet-flow path so both honor the same
// captureNamespaces scope. Returns true if the pair should be kept.
func (f *captureFilter) keepNS(sNS, dNS string) bool {
	if f.excludeNS != nil {
		if (sNS != "" && f.excludeNS.MatchString(sNS)) ||
			(dNS != "" && f.excludeNS.MatchString(dNS)) {
			return false
		}
	}
	if f.includeNS != nil {
		sMatch := sNS != "" && f.includeNS.MatchString(sNS)
		dMatch := dNS != "" && f.includeNS.MatchString(dNS)
		if !sMatch && !dMatch {
			return false
		}
	}
	return true
}

func (f *captureFilter) keep(ev *Event) bool {
	sNS, dNS := ev.Src.Namespace, ev.Dst.Namespace
	sPod, dPod := ev.Src.Pod, ev.Dst.Pod

	// Drop telemetry/health noise by request path (OTel traces, metrics, probes).
	if f.excludePath != nil && ev.Request != nil && f.excludePath.MatchString(ev.Request.Path) {
		return false
	}

	// Exclude wins on either endpoint.
	if f.excludeNS != nil {
		if (sNS != "" && f.excludeNS.MatchString(sNS)) ||
			(dNS != "" && f.excludeNS.MatchString(dNS)) {
			return false
		}
	}

	// Namespace include: at least one endpoint must match.
	if f.includeNS != nil {
		sMatch := sNS != "" && f.includeNS.MatchString(sNS)
		dMatch := dNS != "" && f.includeNS.MatchString(dNS)
		if !sMatch && !dMatch {
			return false
		}
	}

	// Pod include: at least one endpoint pod must match.
	if f.podRe != nil {
		sMatch := sPod != "" && f.podRe.MatchString(sPod)
		dMatch := dPod != "" && f.podRe.MatchString(dPod)
		if !sMatch && !dMatch {
			return false
		}
	}
	return true
}
