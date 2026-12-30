//go:build linux

package main

// ip_resolver.go — Kubernetes pod IP -> {pod, namespace} resolver for the
// service map (CONTRACT.md "Service map (v2)"). Runs an in-cluster shared
// informer over Pods in all namespaces and maintains a thread-safe table
// keyed by pod IP (status.podIP and every entry of status.podIPs).
//
// Non-fatal by design: if in-cluster config or the API server is unreachable,
// StartIPResolver logs and returns; ResolveIP then always reports ok=false and
// callers fall back to Host-header enrichment (enrich.go).

import (
	"context"
	"log"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

type podRef struct {
	pod       string
	namespace string
}

var (
	ipMu    sync.RWMutex
	ipTable = map[string]podRef{}
)

// ResolveIP returns the pod and namespace owning ip, or ok=false if unknown.
func ResolveIP(ip string) (pod, namespace string, ok bool) {
	if ip == "" {
		return "", "", false
	}
	ipMu.RLock()
	r, ok := ipTable[ip]
	ipMu.RUnlock()
	return r.pod, r.namespace, ok
}

// podIPs collects every IP a pod is reachable at.
func podIPs(p *corev1.Pod) []string {
	var ips []string
	if p.Status.PodIP != "" {
		ips = append(ips, p.Status.PodIP)
	}
	for _, pi := range p.Status.PodIPs {
		if pi.IP != "" && pi.IP != p.Status.PodIP {
			ips = append(ips, pi.IP)
		}
	}
	return ips
}

func upsertPod(p *corev1.Pod) {
	ref := podRef{pod: p.Name, namespace: p.Namespace}
	ipMu.Lock()
	for _, ip := range podIPs(p) {
		ipTable[ip] = ref
	}
	ipMu.Unlock()
}

// removePod deletes only IP entries that still point at this pod, so an IP
// already reclaimed by a newer pod is not clobbered.
func removePod(p *corev1.Pod) {
	ref := podRef{pod: p.Name, namespace: p.Namespace}
	ipMu.Lock()
	for _, ip := range podIPs(p) {
		if ipTable[ip] == ref {
			delete(ipTable, ip)
		}
	}
	ipMu.Unlock()
}

func svcClusterIPs(s *corev1.Service) []string {
	var ips []string
	if s.Spec.ClusterIP != "" && s.Spec.ClusterIP != "None" {
		ips = append(ips, s.Spec.ClusterIP)
	}
	for _, ip := range s.Spec.ClusterIPs {
		if ip != "" && ip != "None" && ip != s.Spec.ClusterIP {
			ips = append(ips, ip)
		}
	}
	return ips
}

func upsertSvc(obj interface{}) {
	s, ok := obj.(*corev1.Service)
	if !ok {
		return
	}
	ref := podRef{pod: s.Name, namespace: s.Namespace}
	ipMu.Lock()
	for _, ip := range svcClusterIPs(s) {
		ipTable[ip] = ref
	}
	ipMu.Unlock()
}

func deleteSvc(obj interface{}) {
	s, ok := obj.(*corev1.Service)
	if !ok {
		if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			s, ok = d.Obj.(*corev1.Service)
			if !ok {
				return
			}
		} else {
			return
		}
	}
	ref := podRef{pod: s.Name, namespace: s.Namespace}
	ipMu.Lock()
	for _, ip := range svcClusterIPs(s) {
		if ipTable[ip] == ref {
			delete(ipTable, ip)
		}
	}
	ipMu.Unlock()
}

func nodeIPs(n *corev1.Node) []string {
	var ips []string
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP && a.Address != "" {
			ips = append(ips, a.Address)
		}
	}
	return ips
}

func upsertNode(obj interface{}) {
	n, ok := obj.(*corev1.Node)
	if !ok {
		return
	}
	ref := podRef{pod: n.Name, namespace: "node"}
	ipMu.Lock()
	for _, ip := range nodeIPs(n) {
		// Do not clobber a more specific pod/svc mapping for the same IP.
		if _, exists := ipTable[ip]; !exists {
			ipTable[ip] = ref
		}
	}
	ipMu.Unlock()
}

func deleteNode(obj interface{}) {
	n, ok := obj.(*corev1.Node)
	if !ok {
		if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			n, ok = d.Obj.(*corev1.Node)
			if !ok {
				return
			}
		} else {
			return
		}
	}
	ref := podRef{pod: n.Name, namespace: "node"}
	ipMu.Lock()
	for _, ip := range nodeIPs(n) {
		if ipTable[ip] == ref {
			delete(ipTable, ip)
		}
	}
	ipMu.Unlock()
}

// StartIPResolver builds an in-cluster client and starts the pod informer.
// It never blocks the caller beyond an initial (best-effort) cache sync and
// never fatals: any failure is logged and resolution stays empty.
func StartIPResolver(ctx context.Context) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Printf("ip resolver: no in-cluster config (%v); IP->pod resolution disabled", err)
		return
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Printf("ip resolver: client init failed (%v); IP->pod resolution disabled", err)
		return
	}

	factory := informers.NewSharedInformerFactory(cs, 10*time.Minute)
	inf := factory.Core().V1().Pods().Informer()
	_, err = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if p, ok := obj.(*corev1.Pod); ok {
				upsertPod(p)
			}
		},
		UpdateFunc: func(_, newObj interface{}) {
			if p, ok := newObj.(*corev1.Pod); ok {
				upsertPod(p)
			}
		},
		DeleteFunc: func(obj interface{}) {
			switch t := obj.(type) {
			case *corev1.Pod:
				removePod(t)
			case cache.DeletedFinalStateUnknown:
				if p, ok := t.Obj.(*corev1.Pod); ok {
					removePod(p)
				}
			}
		},
	})
	if err != nil {
		log.Printf("ip resolver: add handler failed (%v); IP->pod resolution disabled", err)
		return
	}

	// Also index Service ClusterIPs -> service name, so a caller whose socket
	// shows the service VIP (pre/post kube-proxy DNAT) still resolves. The
	// service name is stored in the pod field with a "svc/" style rendering via
	// upsertSvc; namespace is the service's namespace.
	svcInf := factory.Core().V1().Services().Informer()
	_, err = svcInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(o interface{}) { upsertSvc(o) },
		UpdateFunc: func(_, o interface{}) { upsertSvc(o) },
		DeleteFunc: func(o interface{}) { deleteSvc(o) },
	})
	if err != nil {
		log.Printf("ip resolver: add svc handler failed (%v)", err)
	}

	// Index Node internal IPs -> node name. hostNetwork pods and node-level
	// clients show the node IP as the socket address, which pod/service tables
	// cannot resolve; this labels them "node/<name>" instead of a bare IP.
	nodeInf := factory.Core().V1().Nodes().Informer()
	_, err = nodeInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(o interface{}) { upsertNode(o) },
		UpdateFunc: func(_, o interface{}) { upsertNode(o) },
		DeleteFunc: func(o interface{}) { deleteNode(o) },
	})
	if err != nil {
		log.Printf("ip resolver: add node handler failed (%v)", err)
	}

	factory.Start(ctx.Done())
	go func() {
		if cache.WaitForCacheSync(ctx.Done(), inf.HasSynced, svcInf.HasSynced, nodeInf.HasSynced) {
			log.Print("ip resolver: pod+svc+node cache synced")
		}
	}()
}
