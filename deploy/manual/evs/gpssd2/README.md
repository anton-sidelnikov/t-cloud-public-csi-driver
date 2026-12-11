# EVS General Purpose SSD V2 Manual Workflow

This scenario checks GPSSD2 disks created with the StorageClass parameters
`volumeType: GPSSD2`, `iops` and `throughput`. It reuses the filesystem and
expansion manifests of the [common](../common/README.md) scenario with the
`tcloud-public-evs-manual-gpssd2` StorageClass.

Prerequisites:

- the prerequisites of the common scenario
- GPSSD2 available in the availability zone of the nodes

## Filesystem volume

```bash
N=tcloud-public-csi-manual
kubectl apply -f deploy/manual/evs/common/namespace.yaml
kubectl apply -f deploy/manual/evs/gpssd2/storageclass.yaml
for f in pvc-filesystem pod-filesystem; do
  sed "s/tcloud-public-evs-manual$/tcloud-public-evs-manual-gpssd2/" deploy/manual/evs/common/$f.yaml | kubectl -n $N apply -f -
done
kubectl -n $N wait --for=condition=Ready pod/evs-fs-pod --timeout=10m
kubectl -n $N exec evs-fs-pod -- cat /data/app/health.txt   # ok
PV=$(kubectl -n $N get pvc evs-fs-pvc -o jsonpath='{.spec.volumeName}')
kubectl get pv "$PV" -o jsonpath='{.spec.csi.volumeAttributes.volumeType}'   # GPSSD2
```

In the console the disk must be of type General Purpose SSD V2 with 3000 IOPS
and 125 MiB/s throughput.

## Online expansion

```bash
kubectl -n $N patch pvc evs-fs-pvc --type=merge -p '{"spec":{"resources":{"requests":{"storage":"20Gi"}}}}'
kubectl -n $N wait --for=jsonpath='{.status.capacity.storage}'=20Gi pvc/evs-fs-pvc --timeout=10m
kubectl -n $N exec evs-fs-pod -- df -h /data
```

The IOPS and throughput of the disk stay unchanged.

## Rejected requests

Missing or invalid performance parameters, and performance parameters on other
disk types, are rejected before any cloud call:

```bash
kubectl -n $N delete pod evs-fs-pod
kubectl -n $N delete pvc evs-fs-pvc
sed "s/manual-gpssd2/manual-gpssd2-bad/; /iops:/d" deploy/manual/evs/gpssd2/storageclass.yaml | kubectl apply -f -
for f in pvc-filesystem pod-filesystem; do
  sed "s/tcloud-public-evs-manual$/tcloud-public-evs-manual-gpssd2-bad/" deploy/manual/evs/common/$f.yaml | kubectl -n $N apply -f -
done
kubectl -n $N describe pvc evs-fs-pvc | grep "must be a positive integer"
kubectl -n $N delete pod evs-fs-pod
kubectl -n $N delete pvc evs-fs-pvc
kubectl delete storageclass tcloud-public-evs-manual-gpssd2-bad

sed "s/manual-gpssd2/manual-gpssd2-bad/; s/GPSSD2/SSD/" deploy/manual/evs/gpssd2/storageclass.yaml | kubectl apply -f -
for f in pvc-filesystem pod-filesystem; do
  sed "s/tcloud-public-evs-manual$/tcloud-public-evs-manual-gpssd2-bad/" deploy/manual/evs/common/$f.yaml | kubectl -n $N apply -f -
done
kubectl -n $N describe pvc evs-fs-pvc | grep "requires volumeType GPSSD2"
```

## Cleanup

```bash
kubectl -n $N delete pod evs-fs-pod --ignore-not-found
kubectl -n $N delete pvc evs-fs-pvc --ignore-not-found
kubectl delete storageclass tcloud-public-evs-manual-gpssd2 tcloud-public-evs-manual-gpssd2-bad --ignore-not-found
```

The console must not keep the deleted disks.
