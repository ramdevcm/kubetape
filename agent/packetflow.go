//go:build linux

package main

// packetflow.go — optional raw-packet capture path. When KUBETAPE_PACKET_IFACE
// is set, the agent additionally runs the tc-eBPF packet engine (pktcapture)
// and POSTs a compact per-connection "flow" — the TCP handshake timeline
// (SYN/SYN-ACK/ACK/DATA/FIN), handshake RTT, and byte counts — to tox's
// /ingest/flow endpoint. This is separate from the L7 syscall capture; it adds
// OSI L3/L4 + handshake visibility. Requires CAP_NET_ADMIN + a real iface.

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ramdevcm/kubetape/agent/pktcapture"
)

// ConnFlow is the wire event posted to tox for a completed/updated TCP
// connection. Times are RFC3339 wall-clock (converted from kernel monotonic).
type ConnFlow struct {
	Node          string                  `json:"node"`
	Src           Endpoint                `json:"src"`
	Dst           Endpoint                `json:"dst"`
	State         string                  `json:"state"`
	HandshakeMs   float64                 `json:"handshakeMs"`
	AcceptMs      float64                 `json:"acceptMs"`
	Complete      bool                    `json:"complete"`
	Packets       int                     `json:"packets"`
	BytesCliToSrv uint32                  `json:"bytesClientToServer"`
	BytesSrvToCli uint32                  `json:"bytesServerToClient"`
	Timeline      []pktcapture.PhaseEntry `json:"timeline"`
	At            string                  `json:"at"`
}

// maybeStartPacketCapture launches the packet engine if configured. Non-fatal:
// any failure is logged and the agent continues with L7-only capture.
func maybeStartPacketCapture(ctx context.Context, node, toxBase string) {
	iface := os.Getenv("KUBETAPE_PACKET_IFACE")
	if iface == "" {
		return
	}
	flowURL := strings.TrimSuffix(strings.TrimSuffix(toxBase, "/ingest"), "/") + "/ingest/flow"
	client := &http.Client{Timeout: 5 * time.Second}
	// Same namespace/pod scope as the L7 path, so packet flows honor
	// captureNamespaces and infra traffic (argocd, kubecost, odigos, etc.) is
	// dropped instead of flooding the Packets view.
	filter := newCaptureFilter()

	// Emit a flow only on a STATE TRANSITION (e.g. →Established, →Closed,
	// →Reset), never on every packet — otherwise an established connection
	// carrying data would POST a flow per packet and flood tox.
	emit := func(p pktcapture.PacketEvent, c *pktcapture.Conn) {
		interesting := c.State == pktcapture.StateEstablished ||
			c.State == pktcapture.StateClosed || c.State == pktcapture.StateReset
		if !interesting || c.State == c.EmitState {
			return
		}
		c.EmitState = c.State
		src := Endpoint{IP: c.Client.SrcIP, Port: c.Client.SrcPort}
		dst := Endpoint{IP: c.Client.DstIP, Port: c.Client.DstPort}
		// enrich both ends to pod/namespace via the same k8s informer the L7
		// path uses, so flows show service names instead of bare IPs.
		if pod, ns, ok := ResolveIP(src.IP); ok {
			src.Pod, src.Namespace = pod, ns
		}
		if pod, ns, ok := ResolveIP(dst.IP); ok {
			dst.Pod, dst.Namespace = pod, ns
		}
		// Honor the same namespace scope as L7 capture — drop infra/telemetry
		// flows (argocd, kubecost, odigos, monitoring, …) so the Packets view
		// shows only the captured app namespaces.
		if !filter.keepNS(src.Namespace, dst.Namespace) {
			return
		}
		f := ConnFlow{
			Node:          node,
			Src:           src,
			Dst:           dst,
			State:         c.State.String(),
			HandshakeMs:   float64(c.HandshakeRTT().Microseconds()) / 1000,
			AcceptMs:      float64(c.ServerAcceptRTT().Microseconds()) / 1000,
			Complete:      c.HandshakeComplete(),
			Packets:       c.Packets,
			BytesCliToSrv: c.BytesCliToSrv,
			BytesSrvToCli: c.BytesSrvToCli,
			Timeline:      c.Timeline,
			At:            time.Now().UTC().Format(time.RFC3339Nano),
		}
		b, err := json.Marshal(&f)
		if err != nil {
			return
		}
		if resp, err := client.Post(flowURL, "application/json", bytes.NewReader(b)); err != nil {
			log.Printf("post flow: %v", err)
		} else {
			resp.Body.Close()
		}
	}

	go func() {
		log.Printf("packet capture: starting on iface %s -> %s", iface, flowURL)
		if err := pktcapture.Run(ctx, iface, emit); err != nil {
			log.Printf("packet capture: stopped: %v%s", err, permissionHint("tcx", err))
		}
	}()
}
