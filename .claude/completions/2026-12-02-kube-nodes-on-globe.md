# Kubernetes nodes on the Hosts globe

- `inspector.KubeNode` now carries `ExternalIP`, `Region`, `Zone` (topology labels, legacy failure-domain fallback).
- `globe.Cache.SetKubeNodes` + `Build(s, now, kubeNodes)`: each kubeconfig/Teleport cluster marker gets one
  `kube-node` pin per node and a `k8s` link marker→node (`internal/globe/kube_nodes.go`).
- Placement: cloud region label table → cached GeoIP of ExternalIP → gateway fallback. Marker moves to its first
  located node; marker status = worst node status.
- `Server.StartKubeNodePoller` (main.go, after Teleport dir) polls `kubectl get nodes` every 5 min; failed cluster
  keeps its last nodes as `unknown`. Public IPs are GeoIP-resolved only when the region is unknown.
- UI: kube-node pins are size 3 (`03-globe-render.js`); HUD is the generic non-host one.
- Not covered: SSH-host k3s clusters (their nodes are already the host pins), poller loop has no unit test.
