# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **LUKS passphrase from the environment.** The node plugin reads `LUKS_PASSPHRASE` and
  uses it for its VFS cache and for every StorageClass without a `node-stage-secret-*`
  reference, so the passphrase can be injected by Vault (e.g. bank-vaults) instead of
  living in a Kubernetes secret. Chart: new `node.extraEnv` and `node.dnsPolicy`,
  `storageClasses[].secret` and `s3StorageClasses[].secret` are now optional, and the node
  container sets an explicit `command` so env-injecting webhooks can wrap it. The node refuses to start if the
  variable still holds an unresolved `vault:` reference. **On an existing install, set it to the
  current secret's passphrase and keep the secret**, or the VFS cache no longer opens and
  volumes provisioned with the secret can no longer be staged; the value must never change
  afterwards (see the README).
- **The encrypted VFS cache volume can now be shrunk, not only grown.** Changing
  `node.vfsCacheSize` and rolling the node pods resizes the existing
  `vfs-cache.luks` in place in either direction: the filesystem, LUKS mapping and
  backing file are converged to the new size. A downsize shrinks the filesystem
  first and is refused — leaving the cache untouched at its current size — when
  the cached contents would not fit, so unuploaded writes are never truncated
  away. It is likewise refused while the cache still holds writes not yet
  uploaded to S3 (`resize2fs` is not crash-safe, so a kill mid-shrink could lose
  the only copy) and when relocating the cached data could run the host disk out
  of space, since the backing file is sparse (the same overcommit that caused
  past `can't read superblock` failures). The resize applies on
  node-pod restart, before the gRPC server starts, so drain the cache or lower
  `rclone-vfs-cache-max-size` before shrinking a busy node; a large shrink can be
  slow, so raise the new `node.startupProbeFailureThreshold` first to avoid a kill
  mid-resize. The configured size has a 128M floor, and an unparseable
  `node.vfsCacheSize` now leaves an existing cache at its current size instead of
  resizing toward the 20G default. The Helm chart no longer hard-fails an upgrade
  that lowers `node.vfsCacheSize` (the `*-vfs-cache-config` ConfigMap it used to
  track the previous size is removed); the driver now enforces shrink safety at
  runtime.

### Changed
- The node takes a volume's LUKS secret reference and `passphraseKey` from its PV
  (`nodeStageSecretRef`, `volumeAttributes`) when it has a reference, not from the current
  StorageClass, so recreating a StorageClass can no longer change the key an existing volume
  is opened with. A secret reference with only a name or only a namespace is now an explicit
  error. These apply to every install, with or without `LUKS_PASSPHRASE`, as does the node
  container's explicit `command` (same binary as the image entrypoint).

### Fixed
- **The VFS cache no longer fails to resize after it has been mounted.**
  `resize2fs` refuses to touch a filesystem that has been mounted since its last
  check — i.e. after essentially any normal mount, not only an unclean kill —
  which the grow path did not account for: it enlarged the backing file and LUKS
  device but the filesystem grow then failed, and because the file already
  matched the target it was never retried, so the extra space stayed unusable.
  The driver now runs `e2fsck -f` before every resize. The resize also confirms
  the LUKS mapping is backed by the loop device it just opened before touching
  anything, so a stale mapping that survived cleanup cannot be resized through
  the wrong device.
- **A LUKS volume can no longer be reformatted after a read error.** `NodeStageVolume`
  ran `mkfs` whenever `blkid` exited non-zero, and `blkid` also exits non-zero when it
  cannot read the device. The driver now formats only when `blkid -p` reports no
  signature *and* the first MiB of the device reads back. Any other result fails the
  stage and leaves the data alone.
- **Sparse backing files are detected, and filled in when the host has space.** A
  backing file created by the `truncate` fallback or by an older driver could promise
  more space than the host disk holds. Once the disk filled up, writes into the
  unallocated range failed, and the mount reported only `can't read superblock` (seen in
  production: a 180 GiB volume on a 150 GiB disk). Now:
  - staging allocates the file's holes, and emits a `BackingFileOvercommitted` warning
    event when the host cannot back them;
  - a failed mount names the unallocated bytes, the free space, and the fix;
  - the free-space guard on the `truncate` fallback counts space already promised to
    other sparse backing files;
  - expanding a file that is already at full size but sparse allocates its holes first.
- **LUKS volumes are pinned to the node that holds their backing file.** The driver
  provisioned `WaitForFirstConsumer` volumes without topology, so PVs carried no
  `nodeAffinity`. When a pod was rescheduled, its data stayed on the old node, or a fresh
  empty container was created on the new one. Nodes now report
  `topology.lukscryptwalker.csi/node`, the plugin advertises
  `VOLUME_ACCESSIBILITY_CONSTRAINTS`, and `CreateVolume` returns the selected node as the
  volume's accessible topology, so new PVs get `nodeAffinity`. The provisioner now runs
  with `--strict-topology=true`. If topology is missing, `CreateVolume` fails instead of
  creating an unpinned volume. `NodeStageVolume` will not create a backing file on any
  node except the one the volume is pinned to. S3 volumes stay unpinned. **PVs created
  before this release keep no `nodeAffinity`, because that field is immutable. Each one
  must be re-created with affinity to the node that holds its backing file.**
- **A repaired S3 mount no longer takes down its successor.** When an rclone session's
  serve loop exits, rclone's teardown unmounts whatever rclone mount it finds *at its path*
  and deletes the mount record stored under that path, without checking that either is
  still its own. Every generation used to mount at the kubelet globalmount, so when a
  repair restarted the last consumer still holding the previous generation, that
  generation's teardown unmounted the fresh mount. The next repair repeated it, killing
  the consumers on every cycle (seen in production: 177 consecutive repairs that did not
  hold, a pgBackRest repo-host killed every 15 minutes, scheduled backups missed). Each
  session now mounts at its own private path under `/var/lib/lukscrypt-cache/sessions`,
  and the globalmount is a bind of it, so a teardown can only ever reach its own session.
  A globalmount that loses its bind while its session is still live is re-bound in place,
  with no remount and no consumer restart. The 14-second settle window, the
  pending-finalizer bookkeeping and the rip-out retry loop are removed.
- **A consumer is never re-bound to a staging path that isn't serving.** Binding the bare
  directory exposed the node's disk, and that bind joins the root filesystem's mount
  propagation group: every later re-bind of the consumer then silently unmounted the
  globalmount too, so the volume was remounted every 30 seconds (seen on a 1.4.3 node:
  26 generations in 15 minutes). The staging path is now verified, and re-exposed from its
  live session if needed, right before the bind.
- The stranded-consumer sweep no longer counts kubelet subPath mounts as proof that a
  device is still served. They pin whatever the bind held when the container started, so
  a container reading a shut-down session through a subPath went unnoticed.
- **Consumers left reading EIO forever after a re-bind.** Bind mounts are made in the
  host mount namespace but were unmounted from the driver's own, so the old mount could
  survive and the fresh bind stacked on top of it. A container started before the re-bind
  keeps the buried mount, whose VFS has already been shut down, and every operation that
  reaches the backend comes back `ListObjects, context canceled` → EIO — while `stat()`,
  which resolves only the topmost mount, reported the path healthy. Unmounts now run in
  the host namespace and unwind every layer, verified against the host mount table.
- The host mount table was parsed into `mountpoint → fstype`, which cannot represent two
  mounts at one path, so stacked mounts were invisible to every check built on it. It now
  keeps the full stack; `HostMountDepth` answers whether a path is *fully* unmounted.
- `consumerMountHealthy` compared `stat()` device numbers and so passed a consumer whose
  container still held a stale mount buried under the live one. It now rejects any
  stacked bind.
- **Consumers stranded on a superseded mount are now recovered.** Re-binding on the host
  never moves a running container: its mounts are its own entries in its own namespace.
  So a consumer whose re-bind it could not see kept reading the old superblock — whose
  VFS is shut down — while the bind path itself looked perfectly healthy. Back-to-back
  reconciles made this routine, because the second one hit the consumer-restart cooldown
  and left the container behind with nothing to revisit it. Every 5 minutes the checker
  now compares what each consumer's containers actually hold (`/proc/<pid>/mountinfo`)
  against the devices the host still resolves, clears any stacked layers, re-points the
  bind, re-checks whether propagation carried it into the container, and restarts only
  those it did not — one per sweep, under the existing per-volume cooldown, so a node
  full of stranded consumers recovers in stages rather than all at once.
- **Silent data loss when a pod moved to another node.** `NodeUnstageVolume` reported
  success while the volume's writes were still only in the node's local VFS cache. That
  success is the CO's signal that the volume may be published elsewhere, so the consumer
  restarted on another node against an S3 prefix missing everything still queued — an
  empty or stale volume, with no error anywhere. Unstaging now fails with
  `FailedPrecondition` until the upload is confirmed, so the consumer cannot be
  rescheduled onto a stale view of its own data.
- Every path that could not observe the write-back queue — a dead FUSE mount, a missing
  VFS after a driver restart, a leaked duplicate VFS — answered "queue empty". These now
  fall back to the on-disk cache metadata, which stays truthful without a live VFS.
- A drain that failed cleared its own `drain-pending` marker, destroying the only record
  that the node still held the volume's sole copy. The marker is now kept on failure and
  cleared only on a confirmed upload.
- Unreadable or truncated VFS cache metadata was treated as "uploaded", which let the
  orphan sweeper reclaim a cache directory holding unuploaded writes. It now counts as
  unuploaded.
- The VFS cache directory was deleted whenever the write-back queue reported empty, even
  if the cache itself still held dirty items; both must now agree.
- The stale-mount checker skipped any volume with a pending drain marker, including ones
  with no drain actually running — which blocked the re-mount that would have uploaded
  the cache. It now skips only volumes with a live drain.

### Added
- Stranded-upload recovery: a periodic sweep re-mounts volumes that kubelet no longer
  stages on this node but whose VFS cache still holds unuploaded writes, uploads them,
  and unmounts. Previously such data was only recoverable by hand.
- `UnuploadedData` warning events on the PVC naming the node that holds unuploaded
  writes. The cache is node-local and the PV records nothing about it, so this is the
  only cluster-visible signal that a volume is pinned to one node.
- `lukscryptwalker.io/force-unstage: "true"` annotation (on the PVC or PV) to unstage a
  volume anyway, abandoning the unuploaded writes. For when S3 is unreachable for good
  and the consumer must be allowed to move. The local cache is kept for manual recovery.
- VFS cache directory cleanup mechanism to prevent I/O errors from full LUKS volume
- Background goroutine for periodic empty directory cleanup in VFS cache
- Disk usage monitoring with configurable threshold for aggressive cache cleanup
- `CachePollInterval` configuration for rclone VFS cache (ensures stale file cleanup)
- New Helm chart parameters: `node.vfsCacheCleanupInterval`, `node.vfsCacheDiskThreshold`
- New StorageClass parameter: `rclone-vfs-cache-poll-interval`

### Fixed
- VFS cache directories not being cleaned up after cache expiration (rclone limitation workaround)
- I/O errors when VFS cache fills up the LUKS-encrypted volume

### Added
- Enterprise-grade CI/CD pipeline with GitHub Actions
- Multi-architecture Docker builds (amd64, arm64)
- Container image signing with cosign and SBOM generation
- Comprehensive security scanning (Gosec, Trivy, CodeQL)
- Automated Helm chart publishing to GitHub Pages
- Dependabot configuration for dependency updates
- Integration tests with Kind cluster
- Contributing guidelines and security policy
- Testing infrastructure and examples

### Changed
- Updated to Go 1.24 for latest features and performance
- Optimized Dockerfile for multi-arch builds
- Enhanced CI pipeline with Alpine-based lightweight images

### Security
- Added container image signing with cosign
- Implemented SBOM generation for supply chain security
- Added comprehensive security scanning in CI

## [1.0.0] - TBD

### Added
- Initial release of LUKSCryptWalker CSI driver
- LUKS encryption for local storage
- S3 backend support with rclone
- Kubernetes CSI compliance
- Helm chart for easy deployment

### Security
- AES-256-XTS encryption by default
- Secure passphrase management via Kubernetes Secrets
- Client-side encryption for S3 storage