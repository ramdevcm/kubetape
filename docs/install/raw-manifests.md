# Install with raw manifests (no Helm)

*Untested.* The manifests in `deploy/k8s/` install the hub and agent with scoped capabilities. They reference `kubetape/tox:dev` and `kubetape/agent:dev`, which you must replace with a published image. They do not include ClickHouse, ingress or auth: use the Helm chart for those.

## 1. Pin the images with kustomize

```sh
git clone https://github.com/ramdevcm/kubetape && cd kubetape
git checkout vX.Y.Z                            # match the image tag
cd deploy/k8s
kustomize edit set image \
  kubetape/tox=ghcr.io/ramdevcm/kubetape-tox:X.Y.Z \
  kubetape/agent=ghcr.io/ramdevcm/kubetape-agent:X.Y.Z
```

(`kubectl kustomize` has no `edit`; install the `kustomize` binary, or append an `images:` block to `kustomization.yaml` by hand.)

## 2. Apply

```sh
kubectl apply -k deploy/k8s
kubectl -n kubetape rollout status deploy/kubetape-tox
kubectl -n kubetape get pods -o wide
kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080
```

## 3. Adjust

| Need | Edit in `20-agent.yaml` |
|------|-------------------------|
| Only some namespaces | add env `KUBETAPE_NAMESPACES: "shop,payments"` |
| Hide infra namespaces | add env `KUBETAPE_EXCLUDE_NAMESPACES: "kube-system,kubetape"` |
| Prometheus metrics | add env `KUBETAPE_METRICS_ADDR: ":9464"` and scrape each node |
| Packet engine (kernel 6.6+) | add env `KUBETAPE_PACKET_IFACE: eth0`, add `NET_ADMIN` to `capabilities.add` |
| Pod Security Admission | label the namespace `pod-security.kubernetes.io/enforce=privileged` |
| Hardened LSM refuses the load | last resort: `privileged: true` |

Every environment variable is listed in `deploy/helm/kubetape/templates/agent.yaml`. Capabilities are explained in [permissions.md](permissions.md).

## Uninstall

```sh
kubectl delete -k deploy/k8s
```
