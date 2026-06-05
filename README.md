# scw-volume-detacher

Watches for Kubernetes Multi-Attach volume errors during Scaleway Kapsule node
upgrades and automatically deletes the stale `VolumeAttachment` so the volume
can re-attach to the new node.

## Background

During a Kapsule node upgrade pods are drained to another node, the node is
upgraded, then drained back. If a pod has a persistent volume the CSI driver
sometimes fails to detach it, leaving the volume stuck with a Multi-Attach
error. Deleting the `VolumeAttachment` resource unblocks the re-attach.

## Build

```bash
go build -o scw-volume-detacher .
```

Or build for Linux (e.g. from macOS):

```bash
GOOS=linux GOARCH=amd64 go build -o scw-volume-detacher .
```

## Run

```bash
./scw-volume-detacher \
  --kubeconfig ~/.kube/config \
  --context my-cluster-context \
  --namespace default        # omit to watch all namespaces
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--kubeconfig` | `""` | Path to kubeconfig (falls back to in-cluster config) |
| `--context` | `""` | Kubeconfig context to use |
| `--namespace` | `""` | Namespace to watch (empty = all namespaces) |

### In-cluster (as a pod)

When running inside the cluster no flags are needed — the tool picks up the
service account credentials automatically:

```bash
./scw-volume-detacher
```

## Example output

```
scw-volume-detacher started — watching all namespaces
[2026-06-05T10:23:01Z] Multi-Attach error on pod production/api-7d9f8b-xkj2p for volume "pvc-abc123"
  deleting VolumeAttachment "csi-abc123..."
  detached successfully (total detached: 1)

^Cshutting down...

=== shutdown summary ===
total volumes detached: 3
per-pod error counts:
  production/api-7d9f8b-xkj2p: 2  [REPEATED]
  production/worker-5c6d9f-mnop: 1
```

Pods that trigger the error more than once are flagged as `[REPEATED]` in the
summary and warned about in real time — useful for spotting recurring issues.
