# OBS

Each volume is a separate OBS bucket, mounted as a file system. Volumes can be shared by pods on many nodes. Existing buckets and their prefixes can be used as volumes too.

Examples: [examples/obs](../examples/obs).

## Installation

The driver runs in its own namespace `tcloud-public-csi-obs` and can be installed next to the other drivers.

1. Make sure the nodes can reach OBS, see [network](#network).

2. Create the cloud secret in the driver namespace with the password credentials, or with `OS_REGION`, `OS_ACCESS_KEY` and `OS_SECRET_KEY`, see [authentication](configuration.md#sfs-general-purpose-and-obs-authentication).

   ```bash
   kubectl create namespace tcloud-public-csi-obs
   kubectl -n tcloud-public-csi-obs apply -f secret.yaml
   ```

3. Install the driver:

   ```bash
   kubectl apply -k deploy/kubernetes/obs      # any cluster
   kubectl apply -k deploy/kubernetes/cce/obs  # CCE clusters
   ```

   Or with [Helm](helm.md): `--set backend=obs` in the namespace `tcloud-public-csi-obs`.

The bundle also adds the StorageClass `tcloud-public-obs`.

## Requirements

- An IAM user that may create and delete buckets, for example with the `OBS Administrator` role, with its password or access keys (AK/SK).
- The nodes reach the OBS endpoint of the region.

## Network

The nodes connect to `https://obs.<region>.otc.t-systems.com`. Either:

- give the nodes internet access, for example through a NAT gateway or EIPs; or
- use a private OBS endpoint and set its URL as `OS_OBS_ENDPOINT` in the cloud secret.

## Capabilities

| Feature          | Support                                                      |
|------------------|--------------------------------------------------------------|
| Access modes     | all, including `ReadWriteMany` and `ReadOnlyMany`            |
| Volume modes     | `Filesystem`                                                 |
| Size             | the requested size is the bucket quota                       |
| Expansion        | yes, raises the quota                                        |
| Snapshots        | no                                                           |
| Encryption       | no                                                           |
| Volume metrics   | yes (`kubelet_volume_stats_*`), updated by OBS with a delay  |
| Existing buckets | whole bucket or a prefix, see [below](#existing-buckets)     |
| Volume health    | with the health monitor, see [Volume Health](#volume-health) |

A bucket is not a POSIX file system: there are no hard links, and file permissions are ignored unless the mount option `enable-perms` is set. Files are owned by root unless set with the `uid` and `gid` mount options; `fsGroup` has no effect.

## StorageClass Parameters

Unknown parameters are rejected.

| Parameter                   | Description                                                                                                                            |
|-----------------------------|----------------------------------------------------------------------------------------------------------------------------------------|
| `bucketType`                | `object` (default): object bucket. `pfs`: parallel file system with fast directory renames, see [Limitations](#limitations).            |
| `deleteData`                | `"true"` deletes the objects in the bucket with the volume. Default: `"false"`.                                                        |
| `csi.storage.k8s.io/fstype` | Must be empty.                                                                                                                         |

Example: [shared.yaml](../examples/obs/shared.yaml), [object.yaml](../examples/obs/object.yaml).

## Mount Options

`mountOptions` of the StorageClass or PersistentVolume are passed to the [GeeseFS](https://github.com/yandex-cloud/geesefs) client without leading dashes, for example:

```yaml
mountOptions:
  - uid=1000
  - gid=1000
  - file-mode=0664
  - dir-mode=0775
```

Options that select the endpoint, region, credentials or log files are set by the driver and rejected.

## Deleting Volumes

OBS deletes only empty buckets. By default the driver keeps buckets that contain objects: deletion fails with a `VolumeFailedDelete` event and is retried until the bucket is empty.

To delete the data with the volume, either set `deleteData: "true"` in the StorageClass, or annotate the PersistentVolume before deleting the claim:

```bash
kubectl annotate pv <pv-name> csi.obs.tcloudpublic.com/delete-data=true
```

The annotation overrides the StorageClass parameter; `false` keeps the data of a volume created with `deleteData: "true"`. Large buckets are emptied over several retries.

Other limits of the service:

- Bucket names are unique across all accounts. The name of a volume is the name of its PersistentVolume, for example `pvc-<uid>`.
- An account can have up to 100 buckets.

## Existing Buckets

To use a bucket that was created outside Kubernetes, create a PersistentVolume with the bucket name as `volumeHandle`. The IAM user of the secret must have access to the bucket.

```yaml
  persistentVolumeReclaimPolicy: Retain
  csi:
    driver: csi.obs.tcloudpublic.com
    volumeHandle: <bucket>            # whole bucket
    # volumeHandle: <bucket>:team-a   # only the objects under team-a/
```

- Use `persistentVolumeReclaimPolicy: Retain`. With `Delete`, deleting the claim deletes the bucket if it is empty, or with its data if requested. For a prefix volume the driver refuses deletion and expansion; set the PV to `Retain` and delete it.
- Metrics of a prefix volume show the usage of the whole bucket.
- Both object buckets and parallel file systems can be used; the driver detects the bucket type when the volume is mounted.

Example: [static.yaml](../examples/obs/static.yaml).

## Volume Health

The optional [health monitor](https://kubernetes-csi.github.io/docs/volume-health-monitor.html) reports buckets that were deleted outside Kubernetes with a `VolumeConditionAbnormal` warning event on the claim. Install it as described for [SFS General Purpose](gpsfs.md#volume-health), with `deploy/kubernetes/obs` (CCE: `deploy/kubernetes/cce/obs`). With [Helm](helm.md), set `healthMonitor.enabled=true`.

## Limitations

- Every mounted volume runs a client pod `tcloud-public-csi-mounter-*` on its node in the driver namespace. Deleting such a pod, or a crash of the client, breaks the mount in the running pods that use the volume; restart them. Pods started afterwards get a new client. Client pods of volumes that no pod uses any more are deleted after about ten minutes.
- Metrics and quota usage are updated by OBS with a delay of up to a few minutes.
- Object buckets have no real directories: renaming a directory copies every object in it.
- Parallel file systems do not keep empty directories created through the mount after the volume is mounted again. Directories that contain files are kept.
- Access keys set in the secret are read when a volume is mounted. After replacing them, restart the pods that use OBS volumes.

## Troubleshooting

```bash
kubectl describe pvc <name>
kubectl -n tcloud-public-csi-obs logs deployment/tcloud-public-csi-controller-obs -c tcloud-public-csi-driver
kubectl -n tcloud-public-csi-obs logs daemonset/tcloud-public-csi-node-obs -c tcloud-public-csi-driver
kubectl -n tcloud-public-csi-obs get pods -l app.kubernetes.io/name=tcloud-public-csi-mounter -o wide
kubectl -n tcloud-public-csi-obs logs <mounter pod>
```

A mount that times out usually means that the nodes cannot reach the OBS endpoint, or that the credentials in the secret are missing or wrong.
