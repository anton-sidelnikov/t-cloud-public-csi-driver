# OBS Manual Test Manifests

Validates the `csi.obs.tcloudpublic.com` driver with one shared
`ReadWriteMany` bucket used by two pods.

## Prerequisites

- The cluster nodes reach the OBS endpoint, see
  [docs/obs.md](../../../docs/obs.md#network).
- The driver is deployed: `kubectl apply -k deploy/kubernetes/obs` (on CCE:
  `deploy/kubernetes/cce/obs`). It runs in its own namespace
  `tcloud-public-csi-obs`; the test workloads use
  `tcloud-public-csi-manual-obs`.
- The cloud secret `tcloud-public-csi-cloud-config` exists in
  `tcloud-public-csi-obs` and contains the password credentials or
  `OS_ACCESS_KEY` and `OS_SECRET_KEY`, see
  [docs/configuration.md](../../../docs/configuration.md#sfs-general-purpose-and-obs-authentication).

## Run

```bash
kubectl apply -k deploy/manual/obs
kubectl -n tcloud-public-csi-manual-obs get pvc obs-pvc -w
kubectl -n tcloud-public-csi-manual-obs wait --for=condition=Ready pod --all --timeout=5m
kubectl -n tcloud-public-csi-manual-obs logs obs-reader
```

The reader log must contain the line written by `obs-writer`. A pod on another
node may see new files up to a minute late.

The bucket is named after the PV and must be listed in the console as a
parallel file system with a quota of 1 GiB:

```bash
PV=$(kubectl -n tcloud-public-csi-manual-obs get pvc obs-pvc -o jsonpath='{.spec.volumeName}')
kubectl get pv "$PV" -o jsonpath='{.spec.csi.volumeHandle}{"\n"}{.spec.csi.volumeAttributes}{"\n"}'
```

Each node that mounts the volume runs a mounter pod in the driver namespace:

```bash
kubectl -n tcloud-public-csi-obs get pods -l app.kubernetes.io/name=tcloud-public-csi-mounter -o wide
```

## Expansion

The bucket quota follows the claim; the pods need no restart.

```bash
kubectl -n tcloud-public-csi-manual-obs patch pvc obs-pvc \
  -p '{"spec":{"resources":{"requests":{"storage":"2Gi"}}}}'
kubectl -n tcloud-public-csi-manual-obs get pvc obs-pvc -w
```

The console must show a quota of 2 GiB.

## Volume stats

```bash
NODE=$(kubectl -n tcloud-public-csi-manual-obs get pod obs-reader -o jsonpath='{.spec.nodeName}')
kubectl get --raw "/api/v1/nodes/${NODE}/proxy/stats/summary" \
  | grep -A12 '"name": "obs-pvc"'
```

`capacityBytes` must be the quota. OBS updates `usedBytes` and the object count
with a delay.

## Existing bucket and directory

Mounts the bucket of `obs-pvc` read-only through static PVs, the whole bucket
and its directory `app`:

```bash
BUCKET=$(kubectl get pv "$PV" -o jsonpath='{.spec.csi.volumeHandle}')
sed "s/BUCKET/${BUCKET}/" deploy/manual/obs/static/static.yaml | kubectl apply -f -
kubectl -n tcloud-public-csi-manual-obs wait --for=condition=Ready pod/obs-static --timeout=5m
kubectl -n tcloud-public-csi-manual-obs logs obs-static
kubectl -n tcloud-public-csi-manual-obs exec obs-static -- touch /app-dir/denied   # Read-only file system
```

The pod log must list `shared.txt` and `app` under `/root-fs` and `app.txt`
under `/app-dir`.

The directory PV has `persistentVolumeReclaimPolicy: Delete`. Deleting its claim
must not delete the bucket; the PV stays `Released` with a `VolumeFailedDelete`
event:

```bash
kubectl -n tcloud-public-csi-manual-obs delete pod obs-static
kubectl -n tcloud-public-csi-manual-obs delete pvc obs-static-app obs-static-root
kubectl get pv obs-manual-static-app obs-manual-static-root   # STATUS Released
kubectl describe pv obs-manual-static-app | grep "not deleted"
kubectl patch pv obs-manual-static-app -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl delete pv obs-manual-static-app obs-manual-static-root
kubectl -n tcloud-public-csi-manual-obs exec obs-reader -- cat /data/app/app.txt   # app
```

## Volume health

Install the driver with the health monitor and check that it reports a static
volume of a missing bucket as `NotFound`, and nothing for `obs-pvc`:

```bash
kubectl apply -k deploy/manual/obs-health
kubectl -n tcloud-public-csi-obs rollout status deployment/tcloud-public-csi-controller-obs
kubectl apply -f deploy/manual/obs/static/missing.yaml
sleep 120
kubectl -n tcloud-public-csi-obs logs deployment/tcloud-public-csi-controller-obs \
  -c csi-external-health-monitor-controller | grep -i "error\|notfound"
kubectl get events -A --field-selector reason=VolumeConditionAbnormal
kubectl delete -f deploy/manual/obs/static/missing.yaml
```

## Deleting a bucket with data

The storage class does not request deleting the data, so the deletion is
refused while the bucket has objects:

```bash
kubectl -n tcloud-public-csi-manual-obs delete pod obs-writer obs-reader
kubectl -n tcloud-public-csi-obs get pods -l app.kubernetes.io/name=tcloud-public-csi-mounter   # none
kubectl -n tcloud-public-csi-manual-obs delete pvc obs-pvc
kubectl get pv "$PV"   # STATUS Released
kubectl describe pv "$PV" | grep "not empty"
```

The bucket must still exist. Request deleting the data on the PV; the retried
deletion then deletes the objects, the PV and the bucket:

```bash
kubectl annotate pv "$PV" csi.obs.tcloudpublic.com/delete-data=true
kubectl wait --for=delete pv/"$PV" --timeout=15m
```

The bucket must no longer be listed in the console.

## Cleanup

```bash
kubectl delete -k deploy/manual/obs --ignore-not-found
```

Buckets with data are deleted with their claim only after the annotation shown
above.
