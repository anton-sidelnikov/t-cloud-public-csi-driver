# Helm

The chart `oci://ghcr.io/anton-sidelnikov/charts/tcloud-public-csi` installs one driver per release. To use several backends, install the chart once per backend, each release in its own namespace. Chart versions match the driver releases; a chart installs the driver image of its version.

From a checkout, use `charts/tcloud-public-csi` instead of the OCI reference; it installs the `latest` image.

## Install

1. EVS only: install the [snapshot CRDs](../README.md#quick-start), if they do not exist yet.

2. Create the cloud secret `tcloud-public-csi-cloud-config` in the release namespace, see [configuration.md](configuration.md):

   ```bash
   kubectl create namespace tcloud-public-csi-obs
   kubectl -n tcloud-public-csi-obs apply -f secret.yaml
   ```

3. Install the driver, set `backend` to `evs`, `sfsturbo`, `gpsfs` or `obs`:

   ```bash
   helm install tcloud-public-csi-obs oci://ghcr.io/anton-sidelnikov/charts/tcloud-public-csi \
     --version <version> --namespace tcloud-public-csi-obs --set backend=obs
   ```

   On CCE add `--set cce=true`.

The release creates the same objects as `deploy/kubernetes/<backend>`, including the StorageClass `tcloud-public-<backend>`. The namespaces used in the documentation are `tcloud-public-csi-system` (EVS) and `tcloud-public-csi-<backend>`; any namespace works.

Helm does not take over objects installed with `kubectl apply -k`. Do not install the chart for a backend that is already installed with kustomize.

## Values

| Value                                                                       | Default                          | Description                                                                                                                       |
|-----------------------------------------------------------------------------|----------------------------------|-----------------------------------------------------------------------------------------------------------------------------------|
| `backend`                                                                   |                                  | Required: `evs`, `sfsturbo`, `gpsfs` or `obs`.                                                                                    |
| `cce`                                                                       | `false`                          | CCE clusters.                                                                                                                     |
| `image.repository`, `image.tag`, `image.pullPolicy`                         | chart version                    | Driver image.                                                                                                                     |
| `imagePullSecrets`                                                          | `[]`                             | Pull secrets of the driver pods.                                                                                                  |
| `secret.name`                                                               | `tcloud-public-csi-cloud-config` | Cloud secret in the release namespace.                                                                                            |
| `secret.create`, `secret.data`                                              | `false`                          | Create the secret from `secret.data`, for example `--set-string secret.data.OS_REGION=eu-de`. Prefer a secret managed separately. |
| `storageClass.create`                                                       | `true`                           | Create the StorageClass.                                                                                                          |
| `storageClass.name`                                                         | `tcloud-public-<backend>`        |                                                                                                                                   |
| `storageClass.isDefault`                                                    | `false`                          | Make it the default StorageClass.                                                                                                 |
| `storageClass.parameters`                                                   | per backend                      | Merged over `volumeType: SSD` (EVS) and `shareType: STANDARD` (SFS Turbo).                                                        |
| `storageClass.reclaimPolicy`, `allowVolumeExpansion`, `volumeBindingMode`, `mountOptions` | `Delete`, `true`, per backend | `volumeBindingMode` is `WaitForFirstConsumer` for EVS and `Immediate` for the others.                                       |
| `healthMonitor.enabled`                                                     | `false`                          | [Volume health](sfsturbo.md#volume-health) for SFS Turbo, SFS General Purpose and OBS.                                            |
| `controller.env`, `node.env`                                                | `[]`                             | Extra [driver settings](configuration.md#driver-settings).                                                                        |
| `controller.*`, `node.*`                                                    |                                  | `resources`, `nodeSelector`, `tolerations`, `affinity`, `priorityClassName`; `controller.replicas`.                               |
| `sidecars.<name>.image`, `sidecars.<name>.extraArgs`                        |                                  | CSI sidecar images and extra arguments.                                                                                           |
| `snapshotController.enabled`                                                | `true`                           | EVS: install the snapshot controller. Disable it if the cluster already runs one.                                                 |
| `volumeSnapshotClass.create`, `name`, `isDefault`, `deletionPolicy`         | `true`, `tcloud-public-evs`      | EVS: the VolumeSnapshotClass.                                                                                                     |

All values: `helm show values oci://ghcr.io/anton-sidelnikov/charts/tcloud-public-csi`.

For example, an EVS StorageClass with General Purpose SSD V2 disks, see [evs.md](evs.md#storageclass-parameters):

```yaml
backend: evs
storageClass:
  parameters:
    volumeType: GPSSD2
    iops: "3000"
    throughput: "125"
```

The chart creates one StorageClass per release. Create further StorageClasses with the provisioner `csi.<backend>.tcloudpublic.com` separately.

## Upgrade and Uninstall

Pass the same values as for the installation:

```bash
helm upgrade tcloud-public-csi-obs oci://ghcr.io/anton-sidelnikov/charts/tcloud-public-csi \
  --version <version> --namespace tcloud-public-csi-obs --set backend=obs
helm uninstall tcloud-public-csi-obs --namespace tcloud-public-csi-obs
```

Uninstalling the driver does not delete volumes. Delete the claims first if the volumes should be deleted; without the driver they cannot be deleted or mounted.
