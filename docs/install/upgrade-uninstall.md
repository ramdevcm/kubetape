# Upgrade and uninstall

*Untested.*

## Upgrade

```sh
helm upgrade kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --reuse-values
kubectl -n kubetape rollout status deploy/kubetape-tox
kubectl -n kubetape rollout status ds/kubetape-agent
```

- Read the release notes for X.Y.Z first. Until 1.0, minor versions may change values.
- `--reuse-values` keeps your overrides but not new defaults. If a release adds values you want (for example new capabilities), save your overrides with `helm get values kubetape -n kubetape -o yaml > my-values.yaml` and use `-f my-values.yaml` instead.
- The agent restarts node by node. Calls in flight during a restart may be missed or reset: watch `kubetape_agent_stream_resets_total`.
- The hub keeps its recent events in memory (`tox.ringSize`); an upgrade clears them. ClickHouse, if enabled, keeps history on its PVC.
- Raw manifests: change the image tags and `kubectl apply -k deploy/k8s`.

## Roll back

```sh
helm history kubetape -n kubetape
helm rollback kubetape <revision> -n kubetape
```

## Uninstall

```sh
helm uninstall kubetape -n kubetape
kubectl delete namespace kubetape        # optional
```

The agent holds no state on the node: eBPF programs are released when the pod exits (they are attached by file descriptor, not pinned). Confirm on a node with `bpftool prog list | grep tracepoint` (none from kubetape should remain).

ClickHouse's PersistentVolumeClaim is **kept** by `helm uninstall` (StatefulSet claims are not deleted). Delete it to drop the data:

```sh
kubectl -n kubetape get pvc
kubectl -n kubetape delete pvc data-kubetape-clickhouse-0   # name from the line above
```

The cluster-scoped objects `ClusterRole`/`ClusterRoleBinding` `kubetape-agent` and the PriorityClass `kubetape-agent` are removed by Helm; with raw manifests, `kubectl delete -k` removes the first two (PriorityClass only exists in the chart).
