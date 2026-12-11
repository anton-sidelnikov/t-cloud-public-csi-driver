# EVS Manual Test Manifests

Manual EVS validation is now split by scenario:

- [common](common/README.md): filesystem, raw block, expansion, and reclaim-policy checks
- [snapshot](snapshot/README.md): ordered snapshot create and restore workflow
- [topology](topology/README.md): availability zone autodetection and topology-aware provisioning
- [kms](kms/README.md): KMS-encrypted volumes, snapshots, and restores
- [gpssd2](gpssd2/README.md): General Purpose SSD V2 disks with provisioned IOPS and throughput

Compatibility entrypoint:

```bash
kubectl apply -k deploy/manual/evs
```

That command applies the `common` scenario bundle.
