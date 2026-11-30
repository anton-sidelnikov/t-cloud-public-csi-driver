# Configuration

## Cloud Secret

The controller and node plugins read the credentials from the secret `tcloud-public-csi-cloud-config` in the driver namespace: `tcloud-public-csi-system` (EVS), `tcloud-public-csi-sfsturbo` (SFS Turbo), `tcloud-public-csi-gpsfs` (SFS General Purpose) and `tcloud-public-csi-obs` (OBS). Template: [deploy/kubernetes/secret.example.yaml](../deploy/kubernetes/secret.example.yaml).

| Key                                                 | Required  | Description                                                                          |
|-----------------------------------------------------|-----------|--------------------------------------------------------------------------------------|
| `OS_AUTH_URL`                                       | not OBS   | IAM endpoint, for example `https://iam.eu-de.otc.t-systems.com/v3`.                  |
| `OS_REGION`                                         | yes       | Region, for example `eu-de`.                                                         |
| `OS_DOMAIN_NAME`                                    | not OBS   | IAM domain (account) name.                                                           |
| `OS_USERNAME`, `OS_PASSWORD`                        | not OBS   | IAM user.                                                                            |
| `OS_PROJECT_ID` or `OS_PROJECT_NAME`                | not OBS   | Project.                                                                             |
| `OS_ACCESS_KEY`, `OS_SECRET_KEY`                    | OBS       | IAM access keys. SFS General Purpose: optional, used instead of the password.        |
| `OS_SECURITY_TOKEN`                                 | no        | SFS General Purpose and OBS: security token of temporary access keys.                |
| `OS_OBS_ENDPOINT`                                   | no        | OBS: private endpoint. Default: `https://obs.<region>.otc.t-systems.com`.            |
| `OS_AVAILABILITY_ZONE`                              | no        | Default zone. Nodes detect their zone themselves; this value is a fallback.          |
| `OS_VPC_ID`, `OS_SUBNET_ID`, `OS_SECURITY_GROUP_ID` | SFS Turbo | Default network of new file systems. `OS_SUBNET_ID` is the network ID of the subnet. |
| `OS_VPC_ID`                                         | SFS GP    | Default VPC allowed to access new file systems.                                      |

## Driver Settings

Set in the controller and node manifests; the defaults fit most clusters.

| Variable                   | Default     | Description                                                                       |
|----------------------------|-------------|-----------------------------------------------------------------------------------|
| `CSI_BACKEND`              | `evs`       | `evs`, `sfsturbo`, `gpsfs` or `obs`.                                              |
| `CSI_DRIVER_NAME`          | per backend | CSI driver name.                                                                  |
| `CSI_MODE`                 | `all`       | `node` in the SFS General Purpose node plugin, which then needs only `OS_REGION`. |
| `CSI_MAX_VOLUMES_PER_NODE` | `32`        | EVS disks per node.                                                               |
| `CSI_MOUNTER_IMAGE`        | own image   | OBS node plugin: image of the bucket client pods.                                 |
| `CSI_REQUEST_TIMEOUT`      | `2m`        | Timeout of cloud operations (`10m` in the SFS Turbo manifests).                   |

## SFS General Purpose Authentication

SFS General Purpose accepts IAM access keys (AK/SK). Either:

- set `OS_REGION`, `OS_ACCESS_KEY` and `OS_SECRET_KEY` of an IAM user; the other `OS_*` keys can then be omitted. Add `OS_SECURITY_TOKEN` for temporary keys, which must be replaced in the secret before they expire; or
- set the password credentials only; the driver then obtains temporary access keys itself and renews them.

Only the controller uses the credentials; the node plugin gets only `OS_REGION` and `OS_AVAILABILITY_ZONE` from the secret.

## OBS Authentication

OBS uses only IAM access keys: set `OS_REGION`, `OS_ACCESS_KEY` and `OS_SECRET_KEY` of an IAM user that may create and delete buckets. The controller and the node plugin both use the keys, the node plugin for mounting and for volume metrics.

Temporary keys with `OS_SECURITY_TOKEN` work only until they expire and are not renewed by the driver; use permanent keys. After replacing the keys in the secret, restart the driver and the pods that use OBS volumes.
