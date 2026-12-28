# Deploy to the `develop` namespace

```sh
docker build -t ghcr.io/easydev-org/easy-agent-github-res:latest .
docker push ghcr.io/easydev-org/easy-agent-github-res:latest

kubectl apply -f deploy/k8s/namespace.yaml
kubectl -n develop create secret generic github-proxy-secrets \
  --from-literal=admin-token="$(openssl rand -hex 24)" \
  --from-literal=github-token="<github token or empty>"
kubectl apply -f deploy/k8s/pvc.yaml -f deploy/k8s/deployment.yaml -f deploy/k8s/service.yaml
# optional external access (edit host first)
kubectl apply -f deploy/k8s/ingress.example.yaml
```

Smoke test from a pod in the cluster:
```sh
curl -s http://github-proxy.develop.svc.cluster.local:8095/healthz
```

Notes:
- One replica only (SQLite single-writer + RWO PVC). Rolling updates use `Recreate`.
- `-host` must be the URL clients use; if you expose through the ingress, point `-host`
  at the ingress URL and update the deployment args.
- Without `-github-token`, Actions runs stay `awaiting_github_token` and nothing leaves the cluster.
- Outbound GitHub traffic uses `-github-proxy` (required if the pod has no direct internet).
- `admin-token`/`github-token` are read from mounted secret files, not command-line flags.
