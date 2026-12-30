//go:build linux

package main

import (
	"strconv"
	"strings"
)

// enrichDst fills ev.Dst from the HTTP Host header when the src agent captured
// an outbound request. In-cluster calls use Kubernetes DNS names, so the Host
// header carries the destination service and namespace directly:
//
//	orders.shop.svc.cluster.local:8080  -> pod/svc="orders" namespace="shop"
//	orders.shop:8080                    -> "orders" / "shop"
//	orders:8080 (same-namespace)        -> "orders" / (src namespace)
//	10.42.0.5:8080 / external host      -> left as-is in ev.Dst.IP
//
// This gives service->service edges without socket-level address capture.
func enrichDst(ev *Event) {
	if ev.Request == nil {
		return
	}
	host := ev.Request.Headers["Host"]
	if host == "" {
		host = ev.Request.Headers["host"]
	}
	if host == "" {
		return
	}

	name, port := host, 0
	if h, p, ok := splitHostPort(host); ok {
		name, port = h, p
	}
	ev.Dst.Port = port

	// IP literal? keep it as the address, no name resolution.
	if isIPLiteral(name) {
		ev.Dst.IP = name
		return
	}

	labels := strings.Split(name, ".")
	switch {
	case len(labels) >= 2: // svc.ns[.svc.cluster.local]
		ev.Dst.Pod = labels[0]
		ev.Dst.Namespace = labels[1]
	case len(labels) == 1: // bare service name -> same namespace as src
		ev.Dst.Pod = labels[0]
		ev.Dst.Namespace = ev.Src.Namespace
	}
}

func splitHostPort(s string) (host string, port int, ok bool) {
	i := strings.LastIndex(s, ":")
	if i < 0 || strings.Contains(s[i+1:], "]") {
		return "", 0, false
	}
	p, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return "", 0, false
	}
	return strings.Trim(s[:i], "[]"), p, true
}

func isIPLiteral(s string) bool {
	if strings.Contains(s, ":") { // IPv6
		return true
	}
	dots := strings.Count(s, ".")
	if dots != 3 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if n, err := strconv.Atoi(part); err != nil || n < 0 || n > 255 {
			return false
		}
	}
	return true
}
