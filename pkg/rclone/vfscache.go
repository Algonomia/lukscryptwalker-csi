package rclone

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/lukscryptwalker-csi/pkg/luks"
	"github.com/rclone/rclone/fs/config"
	"k8s.io/klog"
)

var (
	// vfsCacheSize stores the configured VFS cache size in bytes
	vfsCacheSize int64 = 20 * 1024 * 1024 * 1024 // 20GB default
	// vfsNameMapMu protects reads/writes to the vfsName map file
	vfsNameMapMu sync.Mutex
)

const vfsNameMapFile = VFSCacheBasePath + "/.vfs-names.json"

const (
	// VFSCacheBasePath is the base path for the encrypted VFS cache
	// Mount directly at rclone's default cache location
	VFSCacheBasePath = "/root/.cache/rclone"
	// VFSCacheMapperName is the LUKS mapper name for VFS cache
	VFSCacheMapperName = "luks-vfs-cache"
	// VFSCacheBackingFile is the backing file for VFS cache LUKS volume
	// Stored inside the host-mounted vfs-cache-dir so it persists across pod restarts,
	// allowing rclone to resume syncing cached data that wasn't uploaded before a crash
	VFSCacheBackingFile = "/var/lib/lukscrypt-vfs-cache/vfs-cache.luks"
)

// vfsCacheNodeIDFile records the node ID the cache volume was formatted for.
// The passphrase embeds the node ID, so without this a node rename orphans the
// cache: cryptsetup reports only "No key available with this passphrase", the
// driver exits, and every volume on the node goes down over a lost cache.
// Overridable in tests.
var vfsCacheNodeIDFile = "/var/lib/lukscrypt-vfs-cache/.node-id"

// vfsCachePassphrase derives the cache passphrase, preferring the node ID the
// volume was actually formatted with so renames stay recoverable.
func vfsCachePassphrase(basePassphrase, nodeID string) string {
	if recorded, err := os.ReadFile(vfsCacheNodeIDFile); err == nil {
		if id := strings.TrimSpace(string(recorded)); id != "" && id != nodeID {
			klog.Warningf("VFS cache was formatted for node %q but this node is now %q (renamed?) — "+
				"using the recorded id so the existing cache still opens", id, nodeID)
			return fmt.Sprintf("%s-%s", basePassphrase, id)
		}
	}
	return fmt.Sprintf("%s-%s", basePassphrase, nodeID)
}

// recordVFSCacheNodeID stores the node ID used to format the cache volume.
func recordVFSCacheNodeID(nodeID string) {
	if err := os.WriteFile(vfsCacheNodeIDFile, []byte(nodeID+"\n"), 0600); err != nil {
		klog.Warningf("Could not record VFS cache node id (a node rename will orphan the cache): %v", err)
	}
}

// SetupVFSCache creates and mounts an encrypted LUKS volume for VFS cache
// Returns the mount path or empty string if setup fails
func SetupVFSCache(sizeStr string, basePassphrase string, nodeID string) (string, error) {
	passphrase := vfsCachePassphrase(basePassphrase, nodeID)
	// Mount directly at the rclone cache base path
	mountPath := VFSCacheBasePath

	// A parse failure keeps an existing cache's size (the 20G fallback is only
	// for a fresh one), so track whether the size is known.
	cacheSize := int64(20 * 1024 * 1024 * 1024)
	sizeKnown := false
	if sizeStr != "" {
		if parsed, err := parseSizeToBytes(sizeStr); err == nil && parsed > 0 {
			cacheSize = parsed
			sizeKnown = true
		} else {
			klog.Warningf("Failed to parse VFS cache size '%s'; an existing cache keeps its size, a new one uses 20GB: %v", sizeStr, err)
		}
	}
	vfsCacheSize = cacheSize

	klog.Infof("Setting up encrypted VFS cache: size=%d bytes, backing=%s, mount=%s",
		cacheSize, VFSCacheBackingFile, mountPath)

	// Check if already mounted
	if isVFSCacheMounted(mountPath) {
		info, statErr := os.Stat(VFSCacheBackingFile)
		if sizeKnown && statErr == nil && info.Size() < cacheSize {
			klog.Infof("VFS cache mounted at %s but backing file (%d bytes) is smaller than configured size (%d bytes), unmounting to resize",
				mountPath, info.Size(), cacheSize)
			cleanupStaleVFSCache(mountPath)
		} else {
			// Right size or larger: a shrink waits for the next clean restart
			// rather than lazy-unmounting a live cache.
			klog.Infof("VFS cache already mounted at %s", mountPath)
			if statErr == nil {
				vfsCacheSize = info.Size()
			}
			if err := pinAndVerifyCacheDir(mountPath); err != nil {
				return "", err
			}
			return mountPath, nil
		}
	}

	// Clean up any stale state
	cleanupStaleVFSCache(mountPath)

	// Create directories
	if err := os.MkdirAll(filepath.Dir(VFSCacheBackingFile), 0700); err != nil {
		return "", fmt.Errorf("failed to create VFS cache directory: %w", err)
	}
	if err := os.MkdirAll(mountPath, 0700); err != nil {
		return "", fmt.Errorf("failed to create VFS cache mount directory: %w", err)
	}

	luksManager := luks.NewLUKSManager()

	// Create backing file if it doesn't exist
	if _, err := os.Stat(VFSCacheBackingFile); os.IsNotExist(err) {
		klog.Infof("Creating VFS cache backing file %s with size %d bytes", VFSCacheBackingFile, cacheSize)

		// Create sparse file
		f, err := os.Create(VFSCacheBackingFile)
		if err != nil {
			return "", fmt.Errorf("failed to create VFS cache backing file: %w", err)
		}
		if err := f.Truncate(cacheSize); err != nil {
			_ = f.Close()
			_ = os.Remove(VFSCacheBackingFile)
			return "", fmt.Errorf("failed to set VFS cache backing file size: %w", err)
		}
		_ = f.Close()

		// Setup loop device
		loopDevice, err := setupLoopDevice(VFSCacheBackingFile)
		if err != nil {
			_ = os.Remove(VFSCacheBackingFile)
			return "", fmt.Errorf("failed to setup loop device: %w", err)
		}

		// Format with LUKS
		if err := luksManager.FormatAndOpenLUKS(loopDevice, VFSCacheMapperName, passphrase); err != nil {
			_ = detachLoopDevice(loopDevice)
			_ = os.Remove(VFSCacheBackingFile)
			return "", fmt.Errorf("failed to format LUKS VFS cache: %w", err)
		}

		// Format the mapped device with ext4
		mappedDevice := luksManager.GetMappedDevicePath(VFSCacheMapperName)
		if err := formatExt4(mappedDevice); err != nil {
			_ = luksManager.CloseLUKS(VFSCacheMapperName)
			_ = detachLoopDevice(loopDevice)
			_ = os.Remove(VFSCacheBackingFile)
			return "", fmt.Errorf("failed to format VFS cache filesystem: %w", err)
		}

		// Remember which node ID this volume's passphrase was built from.
		recordVFSCacheNodeID(nodeID)
	} else {
		// Backing file exists, just open it
		loopDevice, err := setupLoopDevice(VFSCacheBackingFile)
		if err != nil {
			return "", fmt.Errorf("failed to setup loop device: %w", err)
		}

		if err := luksManager.OpenLUKS(loopDevice, VFSCacheMapperName, passphrase); err != nil {
			_ = detachLoopDevice(loopDevice)
			// cryptsetup only says "No key available with this passphrase",
			// which explains nothing to whoever is paged at 3am. The
			// passphrase is <base>-<nodeID>, so name both inputs and the
			// way out.
			return "", fmt.Errorf("failed to open the encrypted VFS cache at %s: %w.\n"+
				"The passphrase is derived from the LUKS passphrase (LUKS_PASSPHRASE if set, otherwise the LUKS secret) "+
				"and this node's id (currently %q). "+
				"It fails when the secret was regenerated (helm reinstall with secret.create=true), "+
				"LUKS_PASSPHRASE was set or changed to a different value, "+
				"the node was renamed, or the chart now points at a different secret.\n"+
				"To recover unuploaded writes, open it manually with the ORIGINAL passphrase "+
				"(`printf '%%s-%%s' <old-passphrase> <old-node-id> | cryptsetup luksOpen %s tmp -`) and copy them out; "+
				"otherwise move %s aside and the driver will recreate it — losing only data not yet uploaded to S3",
				VFSCacheBackingFile, err, nodeID, VFSCacheBackingFile, VFSCacheBackingFile)
		}

		// Converge to the configured size when known; the fs is not yet mounted,
		// so resize2fs is safe. vfsCacheSize tracks what actually exists.
		if sizeKnown {
			actual, err := resizeVFSCacheIfNeeded(loopDevice, cacheSize, passphrase, luksManager)
			if err != nil {
				klog.Warningf("VFS cache left at its current size: %v", err)
			}
			if actual > 0 {
				vfsCacheSize = actual
			}
		} else if info, serr := os.Stat(VFSCacheBackingFile); serr == nil {
			vfsCacheSize = info.Size()
		}
	}

	// Mount the encrypted cache
	mappedDevice := luksManager.GetMappedDevicePath(VFSCacheMapperName)
	if err := mountFilesystem(mappedDevice, mountPath); err != nil {
		_ = luksManager.CloseLUKS(VFSCacheMapperName)
		return "", fmt.Errorf("failed to mount VFS cache filesystem: %w", err)
	}

	if err := pinAndVerifyCacheDir(mountPath); err != nil {
		return "", err
	}

	klog.Infof("Successfully set up encrypted VFS cache at %s", mountPath)
	return mountPath, nil
}

// pinAndVerifyCacheDir points rclone's cache at the encrypted volume and proves
// the volume is mounted there. Runs on every path out of SetupVFSCache.
func pinAndVerifyCacheDir(mountPath string) error {
	// Pin rather than inherit: rclone derives the cache dir from
	// os.UserCacheDir() and silently falls back to os.TempDir() if HOME and
	// XDG_CACHE_HOME are unset, putting plaintext outside this LUKS volume.
	if err := config.SetCacheDir(mountPath); err != nil {
		return fmt.Errorf("failed to pin rclone cache dir to %s: %w", mountPath, err)
	}
	if got := config.GetCacheDir(); got != mountPath {
		return fmt.Errorf("rclone cache dir is %s, not the encrypted volume at %s", got, mountPath)
	}
	return VerifyCacheEncrypted()
}

// VerifyCacheEncrypted errors unless the cache path is a distinct mount from
// its parent, i.e. the LUKS volume really is mounted there.
func VerifyCacheEncrypted() error { return verifyCacheEncryptedAt(VFSCacheBasePath) }

// verifyCacheEncryptedAt compares st_dev with the parent's: no mount table,
// so a stale one cannot fool it.
func verifyCacheEncryptedAt(path string) error {
	var cache, parent syscall.Stat_t
	if err := syscall.Stat(path, &cache); err != nil {
		return fmt.Errorf("cannot stat the VFS cache dir %s: %w", path, err)
	}
	if err := syscall.Stat(filepath.Dir(path), &parent); err != nil {
		return fmt.Errorf("cannot stat %s: %w", filepath.Dir(path), err)
	}
	if cache.Dev == parent.Dev {
		return fmt.Errorf("the encrypted VFS cache is NOT mounted at %s (same device as its parent): "+
			"cached file contents would be written to this node's disk in plaintext", path)
	}
	return nil
}

// TeardownVFSCache unmounts and closes the encrypted VFS cache
func TeardownVFSCache() error {
	mountPath := VFSCacheBasePath
	luksManager := luks.NewLUKSManager()

	klog.Infof("Tearing down encrypted VFS cache")

	// Unmount the filesystem
	if err := unmountFilesystem(mountPath); err != nil {
		klog.Warningf("Failed to unmount VFS cache filesystem: %v", err)
	}

	// Close LUKS
	if err := luksManager.CloseLUKS(VFSCacheMapperName); err != nil {
		klog.Warningf("Failed to close LUKS VFS cache: %v", err)
	}

	// Find and detach loop device
	loopDevice, err := findLoopDevice(VFSCacheBackingFile)
	if err == nil && loopDevice != "" {
		_ = detachLoopDevice(loopDevice)
	}

	klog.Infof("Successfully tore down encrypted VFS cache")
	return nil
}

// isVFSCacheMounted checks if the VFS cache is already mounted
func isVFSCacheMounted(mountPath string) bool {
	cmd := exec.Command("mountpoint", "-q", mountPath)
	return cmd.Run() == nil
}

// cleanupStaleVFSCache cleans up any stale VFS cache state
func cleanupStaleVFSCache(mountPath string) {
	luksManager := luks.NewLUKSManager()
	mappedDevice := luksManager.GetMappedDevicePath(VFSCacheMapperName)

	// Unmount if stale mount exists
	if cmd := exec.Command("mountpoint", "-q", mountPath); cmd.Run() == nil {
		klog.Infof("Found stale VFS cache mount at %s, unmounting", mountPath)
		_ = exec.Command("umount", "-l", mountPath).Run()
	}

	// Close LUKS mapper if it exists
	if _, err := os.Stat(mappedDevice); err == nil {
		klog.Infof("Found stale LUKS mapper %s, closing", VFSCacheMapperName)
		_ = luksManager.CloseLUKS(VFSCacheMapperName)
	}

	// Detach loop device if attached
	if _, err := os.Stat(VFSCacheBackingFile); err == nil {
		if loopDevice, err := findLoopDevice(VFSCacheBackingFile); err == nil && loopDevice != "" {
			klog.Infof("Found stale loop device %s, detaching", loopDevice)
			_ = detachLoopDevice(loopDevice)
		}
	}
}

const (
	vfsCacheFSBlockAlign = 4096              // LUKS2/ext4 4K sector; keep payload aligned
	minVFSCacheSize      = 128 * 1024 * 1024 // smaller is almost certainly a misconfig
)

// resizeVFSCacheIfNeeded converges the open, not-yet-mounted VFS cache to the
// configured size, returning the actual size afterwards (unchanged on refusal).
// Grow runs file→loop→LUKS→fs and shrink fs→LUKS→file; see the branches.
func resizeVFSCacheIfNeeded(loopDevice string, targetFileSize int64, passphrase string, luksManager *luks.LUKSManager) (int64, error) {
	mapper := VFSCacheMapperName
	mappedDevice := luksManager.GetMappedDevicePath(mapper)

	st, err := luksManager.GetLUKSMappingStatus(mapper)
	if err != nil {
		return 0, fmt.Errorf("cannot read VFS cache LUKS status: %w", err)
	}

	// A stale mapping on a different loop can survive cleanup; resizing through
	// our loop then would corrupt data.
	if st.BackingDevice != "" && loopDevice != "" && st.BackingDevice != loopDevice {
		return 0, fmt.Errorf("VFS cache LUKS mapping is backed by %s, not the loop device %s just opened; skipping resize",
			st.BackingDevice, loopDevice)
	}

	offsetBytes := st.OffsetSectors * 512
	if offsetBytes < 1<<20 || offsetBytes > 64<<20 {
		return 0, fmt.Errorf("implausible VFS cache LUKS data offset %d bytes; skipping resize", offsetBytes)
	}

	currentPayload := st.SizeSectors * 512
	currentFileSize := offsetBytes + currentPayload

	if targetFileSize < minVFSCacheSize {
		return currentFileSize, fmt.Errorf("configured VFS cache size %d bytes is below the %d-byte minimum; keeping current size",
			targetFileSize, minVFSCacheSize)
	}
	targetPayload := (targetFileSize - offsetBytes) / vfsCacheFSBlockAlign * vfsCacheFSBlockAlign
	exactFileSize := offsetBytes + targetPayload

	switch {
	// A sub-block difference is rounding, not a real change. fsck/resize2fs run
	// only to finish an interrupted grow (fs smaller than the mapping).
	case targetPayload-currentPayload < vfsCacheFSBlockAlign && currentPayload-targetPayload < vfsCacheFSBlockAlign:
		klog.V(4).Infof("VFS cache size unchanged (%d bytes), no resize needed", currentFileSize)
		if fsBytes, err := ext4SizeBytes(mappedDevice); err == nil && currentPayload-fsBytes >= vfsCacheFSBlockAlign {
			if err := fsckExt4(mappedDevice); err != nil {
				return currentFileSize, fmt.Errorf("fsck of VFS cache failed, leaving size unchanged: %w", err)
			}
			if out, rerr := runFSCmd("resize2fs", mappedDevice); rerr != nil {
				return currentFileSize, fmt.Errorf("failed to grow VFS cache filesystem to the LUKS device: %v (%s)", rerr, out)
			}
		}
		return currentFileSize, nil

	case targetPayload > currentPayload:
		klog.Infof("Growing VFS cache from %d to %d bytes", currentFileSize, exactFileSize)
		if err := fsckExt4(mappedDevice); err != nil {
			return currentFileSize, fmt.Errorf("fsck of VFS cache failed, leaving size unchanged: %w", err)
		}
		if err := os.Truncate(VFSCacheBackingFile, exactFileSize); err != nil {
			return currentFileSize, fmt.Errorf("failed to expand VFS cache backing file: %w", err)
		}
		if out, err := runFSCmd("losetup", "-c", loopDevice); err != nil {
			return currentFileSize, fmt.Errorf("failed to refresh loop device %s: %v (%s)", loopDevice, err, out)
		}
		if err := luksManager.ResizeLUKS(mapper, passphrase); err != nil {
			return currentFileSize, fmt.Errorf("failed to resize LUKS VFS cache: %w", err)
		}
		if out, err := runFSCmd("resize2fs", mappedDevice); err != nil {
			return currentFileSize, fmt.Errorf("failed to grow VFS cache filesystem: %v (%s)", err, out)
		}
		klog.Infof("Successfully grew VFS cache to %d bytes", exactFileSize)
		return exactFileSize, nil

	default: // shrink
		if st.BackingDevice == "" {
			return currentFileSize, fmt.Errorf("cannot confirm the VFS cache LUKS mapping's backing device; refusing to shrink")
		}
		klog.Infof("Shrinking VFS cache from %d to %d bytes", currentFileSize, exactFileSize)
		if err := fsckExt4(mappedDevice); err != nil {
			return currentFileSize, fmt.Errorf("fsck of VFS cache failed, leaving size unchanged: %w", err)
		}
		if vfsCacheHasUnuploadedData(mappedDevice) {
			return currentFileSize, fmt.Errorf("VFS cache holds writes not yet uploaded to S3; refusing to shrink until they drain (a kill mid-shrink could lose the only copy) — let the cache finish uploading, then retry")
		}
		// shrinkExt4 refuses (fs untouched) if the data would not fit.
		if err := shrinkExt4(mappedDevice, VFSCacheBackingFile, targetPayload); err != nil {
			return currentFileSize, err
		}
		if err := luksManager.ResizeLUKSTo(mapper, passphrase, targetPayload/512); err != nil {
			return currentFileSize, fmt.Errorf("failed to shrink LUKS VFS cache: %w", err)
		}
		// Backing file is cut last; an oversized file on failure is wasted space,
		// not data loss, so report the real (smaller) size.
		if err := os.Truncate(VFSCacheBackingFile, exactFileSize); err != nil {
			klog.Warningf("Shrank VFS cache but could not truncate backing file to %d bytes: %v", exactFileSize, err)
		} else if out, err := runFSCmd("losetup", "-c", loopDevice); err != nil {
			klog.Warningf("Shrank VFS cache but could not refresh loop device %s: %v (%s)", loopDevice, err, out)
		}
		klog.Infof("Successfully shrank VFS cache to %d bytes", exactFileSize)
		return exactFileSize, nil
	}
}

// runFSCmd runs a filesystem tool under the C locale (stable output) and returns
// the trimmed combined output.
func runFSCmd(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// fsckExt4 runs a forced e2fsck, required before resize2fs once a filesystem has
// been mounted since its last check. Exit < 4 is clean or corrected; 4+ is
// unrepairable, so abort rather than resize over damage.
func fsckExt4(device string) error {
	cmd := exec.Command("e2fsck", "-f", "-p", device)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if code := ee.ExitCode(); code < 4 {
			klog.Infof("e2fsck corrected VFS cache filesystem problems (exit %d)", code)
			return nil
		}
		return fmt.Errorf("e2fsck exit %d: %s", ee.ExitCode(), strings.TrimSpace(string(out)))
	}
	return fmt.Errorf("could not run e2fsck: %v (%s)", err, strings.TrimSpace(string(out)))
}

// shrinkExt4 shrinks the ext4 on device to at most targetBytes (a multiple of
// 1024), refusing without touching it when the data would not fit or relocating
// it could exhaust the host disk. Caller runs fsckExt4 first; fs not mounted.
func shrinkExt4(device, backingFile string, targetBytes int64) error {
	_, blockSize, err := ext4Geometry(device)
	if err != nil {
		return err
	}

	// Check the minimum ourselves so the log names used-vs-target.
	minBlocks, err := ext4MinBlocks(device)
	if err != nil {
		return err
	}
	minBytes := minBlocks * blockSize
	if minBytes > targetBytes {
		return fmt.Errorf("VFS cache holds %d bytes of data, which does not fit the requested %d-byte cache; "+
			"keeping the current size. Drain the cache to S3, or lower rclone-vfs-cache-max-size, before shrinking",
			minBytes, targetBytes)
	}

	if err := ensureShrinkHostSpace(backingFile, minBytes); err != nil {
		return err
	}

	if cur, err := ext4SizeBytes(device); err == nil && cur <= targetBytes {
		return nil // already small enough
	}

	// Suffix is required; a bare number means filesystem blocks. targetBytes is
	// 4K-aligned, so /1024 is exact.
	if out, err := runFSCmd("resize2fs", device, fmt.Sprintf("%dK", targetBytes/1024)); err != nil {
		return fmt.Errorf("failed to shrink VFS cache filesystem: %v (%s)", err, out)
	}

	// Never let the LUKS mapping or backing file be cut below the real fs.
	nowBytes, err := ext4SizeBytes(device)
	if err != nil {
		return err
	}
	if nowBytes > targetBytes {
		return fmt.Errorf("VFS cache filesystem is %d bytes after shrink, larger than the %d-byte target; aborting", nowBytes, targetBytes)
	}
	return nil
}

// ext4SizeBytes returns an ext4 filesystem's size in bytes.
func ext4SizeBytes(device string) (int64, error) {
	blockCount, blockSize, err := ext4Geometry(device)
	if err != nil {
		return 0, err
	}
	return blockCount * blockSize, nil
}

// ext4Geometry reads an ext4 filesystem's block count and block size.
func ext4Geometry(device string) (blockCount, blockSize int64, err error) {
	out, err := runFSCmd("dumpe2fs", "-h", device)
	if err != nil {
		return 0, 0, fmt.Errorf("dumpe2fs %s failed: %v (%s)", device, err, out)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Block count:"); ok {
			blockCount, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		} else if v, ok := strings.CutPrefix(line, "Block size:"); ok {
			blockSize, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	if blockCount <= 0 || blockSize <= 0 {
		return 0, 0, fmt.Errorf("could not parse ext4 geometry from dumpe2fs of %s", device)
	}
	return blockCount, blockSize, nil
}

// ext4MinBlocks returns resize2fs's estimate of the fewest blocks the data needs.
func ext4MinBlocks(device string) (int64, error) {
	out, err := runFSCmd("resize2fs", "-P", device)
	if err != nil {
		return 0, fmt.Errorf("resize2fs -P %s failed: %v (%s)", device, err, out)
	}
	// "Estimated minimum size of the filesystem: N" — last integer token (the
	// version banner is on an earlier line).
	fields := strings.Fields(out)
	for i := len(fields) - 1; i >= 0; i-- {
		if n, perr := strconv.ParseInt(fields[i], 10, 64); perr == nil {
			return n, nil
		}
	}
	return 0, fmt.Errorf("could not parse resize2fs -P output: %q", out)
}

// ensureShrinkHostSpace refuses a shrink that could run the sparse backing
// file's host disk out of space mid-relocation. Newly allocated host blocks
// cannot exceed either the data that moves (movableBytes) or the file's holes.
func ensureShrinkHostSpace(backingFile string, movableBytes int64) error {
	var fst syscall.Stat_t
	if err := syscall.Stat(backingFile, &fst); err != nil {
		return fmt.Errorf("cannot stat %s before shrink: %w", backingFile, err)
	}
	// st_blocks can exceed the size via metadata, so clamp holes at 0.
	holes := fst.Size - fst.Blocks*512
	if holes < 0 {
		holes = 0
	}
	needed := movableBytes
	if holes < needed {
		needed = holes
	}
	if needed <= 0 {
		return nil
	}
	var vfs syscall.Statfs_t
	dir := filepath.Dir(backingFile)
	if err := syscall.Statfs(dir, &vfs); err != nil {
		return fmt.Errorf("statfs %s before shrink: %w", dir, err)
	}
	if avail := int64(vfs.Bavail) * int64(vfs.Bsize); avail < needed {
		return fmt.Errorf("refusing to shrink the VFS cache: relocating up to %d bytes could need host space %s lacks (%d bytes free); "+
			"free space, or run `fallocate -l $(stat -c %%s %s) %s` to fully back the file first", needed, dir, avail, backingFile, backingFile)
	}
	return nil
}

// vfsCacheHasUnuploadedData mounts the cache read-only at a temp dir and reports
// whether any volume still holds writes not yet in S3. Errs towards true on any
// uncertainty. The device must be fsck'd first; a read-only mount leaves the
// superblock's clean state untouched.
func vfsCacheHasUnuploadedData(mappedDevice string) bool {
	tmp, err := os.MkdirTemp("", "vfs-cache-scan-")
	if err != nil {
		klog.Warningf("Could not create temp dir to scan VFS cache for unuploaded data: %v", err)
		return true
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if out, err := runFSCmd("mount", "-o", "ro", mappedDevice, tmp); err != nil {
		klog.Warningf("Could not mount VFS cache read-only to scan for unuploaded data: %v (%s)", err, out)
		return true
	}
	defer func() {
		if out, err := runFSCmd("umount", tmp); err != nil {
			klog.Warningf("Could not unmount temporary VFS cache scan dir %s: %v (%s)", tmp, err, out)
		}
	}()

	return len(volumesWithUnuploadedDataAt(tmp)) > 0
}

// Helper functions (these might already exist in syncmanager.go, but included for completeness)

func setupLoopDevice(backingFile string) (string, error) {
	cmd := exec.Command("losetup", "-f", "--show", backingFile)
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("losetup failed: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func findLoopDevice(backingFile string) (string, error) {
	cmd := exec.Command("losetup", "-j", backingFile)
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(output))
	if line == "" {
		return "", fmt.Errorf("no loop device found")
	}
	parts := strings.Split(line, ":")
	if len(parts) > 0 {
		return parts[0], nil
	}
	return "", fmt.Errorf("could not parse losetup output")
}

func detachLoopDevice(loopDevice string) error {
	cmd := exec.Command("losetup", "-d", loopDevice)
	return cmd.Run()
}

func formatExt4(device string) error {
	cmd := exec.Command("mkfs.ext4", "-F", device)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func mountFilesystem(device, mountPath string) error {
	// Check if already mounted
	data, _ := os.ReadFile("/proc/mounts")
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == mountPath {
			klog.Infof("Filesystem already mounted at %s", mountPath)
			return nil
		}
	}

	cmd := exec.Command("mount", device, mountPath)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func unmountFilesystem(mountPath string) error {
	cmd := exec.Command("umount", mountPath)
	return cmd.Run()
}

// GetVFSCacheSize returns the configured VFS cache size in bytes
func GetVFSCacheSize() int64 {
	return vfsCacheSize
}

const drainPendingDir = VFSCacheBasePath + "/.drain-pending"

// SaveDrainPending writes a marker file indicating that volumeID has an
// in-progress drain. The marker survives process restarts because it lives
// inside the LUKS-backed VFS cache filesystem.
func SaveDrainPending(volumeID string) {
	if err := os.MkdirAll(drainPendingDir, 0700); err != nil {
		klog.Warningf("Volume %s: failed to create drain-pending dir: %v", volumeID, err)
		return
	}
	path := filepath.Join(drainPendingDir, volumeID)
	if err := os.WriteFile(path, []byte{}, 0600); err != nil {
		klog.Warningf("Volume %s: failed to write drain-pending marker: %v", volumeID, err)
	}
}

// ClearDrainPending removes the drain-pending marker for volumeID.
func ClearDrainPending(volumeID string) {
	path := filepath.Join(drainPendingDir, volumeID)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		klog.Warningf("Volume %s: failed to remove drain-pending marker: %v", volumeID, err)
	}
}

// ListDrainPending returns the volumeIDs that have a persistent drain-pending
// marker, indicating an incomplete drain from a previous driver instance.
func ListDrainPending() []string {
	entries, err := os.ReadDir(drainPendingDir)
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("Failed to read drain-pending dir: %v", err)
		}
		return nil
	}
	result := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			result = append(result, e.Name())
		}
	}
	return result
}

// LoadVFSNameMap reads the persisted volumeID→vfsName mapping from disk.
// Returns an empty map if the file does not exist or cannot be read.
func LoadVFSNameMap() map[string]string {
	data, err := os.ReadFile(vfsNameMapFile)
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("Failed to read VFS name map file %s: %v", vfsNameMapFile, err)
		}
		return make(map[string]string)
	}

	m := make(map[string]string)
	if err := json.Unmarshal(data, &m); err != nil {
		klog.Warningf("Failed to parse VFS name map file %s: %v", vfsNameMapFile, err)
		return make(map[string]string)
	}
	return m
}

// writeVFSNameMap writes the volumeID→vfsName mapping to disk.
// Caller must hold vfsNameMapMu.
func writeVFSNameMap(m map[string]string) {
	data, err := json.Marshal(m)
	if err != nil {
		klog.Warningf("Failed to marshal VFS name map: %v", err)
		return
	}
	if err := os.WriteFile(vfsNameMapFile, data, 0600); err != nil {
		klog.Warningf("Failed to write VFS name map file %s: %v", vfsNameMapFile, err)
	}
}

// SaveVFSName persists a volumeID→vfsName mapping to the JSON file.
func SaveVFSName(volumeID, vfsName string) {
	vfsNameMapMu.Lock()
	defer vfsNameMapMu.Unlock()

	m := LoadVFSNameMap()
	m[volumeID] = vfsName
	writeVFSNameMap(m)
	klog.V(4).Infof("Saved VFS name mapping: %s -> %s", volumeID, vfsName)
}

// RemoveVFSName removes a volumeID entry from the persisted mapping.
func RemoveVFSName(volumeID string) {
	vfsNameMapMu.Lock()
	defer vfsNameMapMu.Unlock()

	m := LoadVFSNameMap()
	if _, exists := m[volumeID]; !exists {
		return
	}
	delete(m, volumeID)
	writeVFSNameMap(m)
	klog.V(4).Infof("Removed VFS name mapping for volume %s", volumeID)
}

// CleanupOrphanedVFSCacheDirs removes cache dirs no live volume needs. isActive
// is consulted per candidate, so the persisted map alone never causes a delete.
func CleanupOrphanedVFSCacheDirs(isActive func(volumeID string) bool) {
	vfsNameMapMu.Lock()
	defer vfsNameMapMu.Unlock()

	m := LoadVFSNameMap()

	changed := false
	for volumeID, vfsName := range m {
		if isActive(volumeID) {
			continue
		}
		klog.Infof("Cleaning up orphaned VFS cache for volume %s: %s/vfs/%s", volumeID, VFSCacheBasePath, vfsName)
		removeVFSCacheDirsAt(VFSCacheBasePath, vfsName)
		delete(m, volumeID)
		changed = true
		klog.Infof("Successfully removed orphaned VFS cache for volume %s", volumeID)
	}

	if changed {
		writeVFSNameMap(m)
	}

	sweepUnmappedVFSCacheDirsAt(VFSCacheBasePath, m, isActive)
}

// removeVFSCacheDirsAt deletes a VFS name's data and metadata directories.
func removeVFSCacheDirsAt(base, vfsName string) {
	cacheDir := fmt.Sprintf("%s/vfs/%s", base, vfsName)
	metaDir := fmt.Sprintf("%s/vfsMeta/%s", base, vfsName)
	if err := os.RemoveAll(cacheDir); err != nil {
		klog.Warningf("Failed to remove VFS cache dir %s: %v", cacheDir, err)
	}
	if err := os.RemoveAll(metaDir); err != nil {
		klog.Warningf("Failed to remove VFS meta dir %s: %v", metaDir, err)
	}
}

// sweepUnmappedVFSCacheDirsAt reclaims cache dirs the name map does not point
// at: abandoned generations and leftovers from a lost map file. Dirs holding
// unuploaded items are the only copy of those writes, so they are kept.
func sweepUnmappedVFSCacheDirsAt(base string, m map[string]string, isActive func(volumeID string) bool) {
	entries, err := os.ReadDir(filepath.Join(base, "vfs"))
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("Could not scan VFS cache dirs: %v", err)
		}
		return
	}

	mapped := make(map[string]bool, len(m))
	for _, name := range m {
		mapped[name] = true
	}

	for _, e := range entries {
		if !e.IsDir() || mapped[e.Name()] {
			continue
		}
		vfsName := e.Name()
		volumeID := volumeIDOfVFSName(vfsName)
		active := isActive(volumeID)

		if active && vfsName == volumeID {
			continue // live volume's current cache, just not in the map yet
		}
		if hasDirtyCacheItemsAt(base, vfsName) {
			klog.Errorf("VFS cache dir %s/vfs/%s belongs to no live mount but still holds items that were never "+
				"uploaded; keeping it. Recover them manually — nothing else will.", base, vfsName)
			continue
		}
		if active {
			klog.Infof("Reclaiming abandoned VFS cache generation %s of live volume %s (nothing unuploaded left)",
				vfsName, volumeID)
		} else {
			klog.Infof("Reclaiming VFS cache dir %s of deleted volume %s", vfsName, volumeID)
		}
		removeVFSCacheDirsAt(base, vfsName)
	}
}

// HasUnuploadedData reports whether any on-disk VFS cache for this volume still
// holds writes that never reached S3 — across every generation, since a mount
// that hit a leaked VFS name strands its data under a .gN suffix. This is the
// only evidence available once the in-memory mount manager is gone (driver
// restart), so callers must consult it before declaring a volume unstaged.
func HasUnuploadedData(volumeID string) bool {
	return hasUnuploadedDataAt(VFSCacheBasePath, volumeID)
}

// VolumesWithUnuploadedData lists the volumes whose on-disk VFS cache still
// holds writes that never reached S3. Used to find volumes the CO has stopped
// asking about: no CSI call will ever be made for them again, so without this
// sweep their cached writes have no remaining path to S3.
func VolumesWithUnuploadedData() []string {
	return volumesWithUnuploadedDataAt(VFSCacheBasePath)
}

func volumesWithUnuploadedDataAt(base string) []string {
	entries, err := os.ReadDir(filepath.Join(base, "vfsMeta"))
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("Could not scan VFS cache metadata for unuploaded data: %v", err)
		}
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		volumeID := volumeIDOfVFSName(e.Name())
		if seen[volumeID] || !hasDirtyCacheItemsAt(base, e.Name()) {
			continue
		}
		seen[volumeID] = true
		out = append(out, volumeID)
	}
	sort.Strings(out)
	return out
}

func hasUnuploadedDataAt(base, volumeID string) bool {
	if volumeID == "" {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(base, "vfsMeta"))
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		klog.Warningf("Could not scan VFS cache metadata for volume %s (%v); treating it as holding unuploaded data",
			volumeID, err)
		return true
	}
	for _, e := range entries {
		if !e.IsDir() || volumeIDOfVFSName(e.Name()) != volumeID {
			continue
		}
		if hasDirtyCacheItemsAt(base, e.Name()) {
			return true
		}
	}
	return false
}

// hasDirtyCacheItemsAt reports unuploaded writes, erring towards "dirty": an
// unreadable metadata tree is no evidence the data reached S3.
func hasDirtyCacheItemsAt(base, vfsName string) bool {
	metaRoot := filepath.Join(base, "vfsMeta", vfsName)
	dirty := false
	err := filepath.WalkDir(metaRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if isCacheItemDirty(path) {
			dirty = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		klog.Warningf("Could not check %s for unuploaded items (%v); treating it as dirty", metaRoot, err)
		return true
	}
	return dirty
}
