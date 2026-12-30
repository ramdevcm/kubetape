//go:build linux

package main

import "testing"

func TestEnrichDst(t *testing.T) {
	cases := []struct {
		host, srcNs           string
		wantPod, wantNs, wIP  string
		wantPort              int
	}{
		{"orders.shop.svc.cluster.local:8080", "", "orders", "shop", "", 8080},
		{"orders.shop:8080", "", "orders", "shop", "", 8080},
		{"orders:8080", "frontendns", "orders", "frontendns", "", 8080},
		{"payments.shop", "", "payments", "shop", "", 0},
		{"10.42.0.5:8080", "", "", "", "10.42.0.5", 8080},
	}
	for _, c := range cases {
		ev := &Event{
			Src:     Endpoint{Namespace: c.srcNs},
			Request: &Request{Headers: map[string]string{"Host": c.host}},
		}
		enrichDst(ev)
		if ev.Dst.Pod != c.wantPod || ev.Dst.Namespace != c.wantNs ||
			ev.Dst.IP != c.wIP || ev.Dst.Port != c.wantPort {
			t.Errorf("%s: got pod=%q ns=%q ip=%q port=%d",
				c.host, ev.Dst.Pod, ev.Dst.Namespace, ev.Dst.IP, ev.Dst.Port)
		}
	}
}
