package rclone

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestEnsureShrinkHostSpace(t *testing.T) {
	dir := t.TempDir()

	// Fully written, unaligned (st_blocks*512 > st_size): no holes, must pass.
	full := filepath.Join(dir, "full")
	if err := os.WriteFile(full, make([]byte, 4097), 0600); err != nil {
		t.Fatalf("write full file: %v", err)
	}
	if err := ensureShrinkHostSpace(full, 1<<40); err != nil {
		t.Fatalf("fully-backed file was refused: %v", err)
	}

	// Sparse file whose holes exceed free space: must be refused.
	var vfs syscall.Statfs_t
	if err := syscall.Statfs(dir, &vfs); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	free := int64(vfs.Bavail) * int64(vfs.Bsize)
	sparse := filepath.Join(dir, "sparse")
	f, err := os.Create(sparse)
	if err != nil {
		t.Fatalf("create sparse: %v", err)
	}
	if err := f.Truncate(free + (1 << 30)); err != nil {
		_ = f.Close()
		t.Skipf("cannot create an oversized sparse file here: %v", err)
	}
	_ = f.Close()
	if err := ensureShrinkHostSpace(sparse, free+(1<<30)); err == nil {
		t.Fatal("sparse file larger than free space was not refused")
	}
}

func requireExt4Tools(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"mkfs.ext4", "e2fsck", "resize2fs", "dumpe2fs"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("needs %s", bin)
		}
	}
}

// makeExt4Image builds a sizeBytes ext4 image prefilled with dataBytes of real
// in-use blocks.
func makeExt4Image(t *testing.T, sizeBytes, dataBytes int64) string {
	t.Helper()
	dir := t.TempDir()
	img := filepath.Join(dir, "fs.img")

	args := []string{"-q", "-F"}
	if dataBytes > 0 {
		src := filepath.Join(dir, "src")
		if err := os.MkdirAll(src, 0700); err != nil {
			t.Fatalf("mkdir src: %v", err)
		}
		blob := make([]byte, dataBytes)
		for i := range blob { // non-zero: not stored sparsely
			blob[i] = byte(i)
		}
		if err := os.WriteFile(filepath.Join(src, "blob"), blob, 0600); err != nil {
			t.Fatalf("write blob: %v", err)
		}
		args = append(args, "-d", src)
	}

	f, err := os.Create(img)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	if err := f.Truncate(sizeBytes); err != nil {
		_ = f.Close()
		t.Fatalf("truncate image: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close image: %v", err)
	}
	args = append(args, img)
	if out, err := exec.Command("mkfs.ext4", args...).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4 %v: %v (%s)", args, err, out)
	}
	return img
}

func TestFsckExt4AcceptsCleanFilesystem(t *testing.T) {
	requireExt4Tools(t)
	img := makeExt4Image(t, 64<<20, 0)
	if err := fsckExt4(img); err != nil {
		t.Fatalf("fsckExt4 on a clean filesystem: %v", err)
	}
}

func TestShrinkExt4FitsAndIsIdempotent(t *testing.T) {
	requireExt4Tools(t)
	img := makeExt4Image(t, 64<<20, 8<<20)
	if err := fsckExt4(img); err != nil {
		t.Fatalf("fsck: %v", err)
	}

	target := int64(32 << 20)
	if err := shrinkExt4(img, img, target); err != nil {
		t.Fatalf("shrinkExt4 to %d: %v", target, err)
	}
	size, err := ext4SizeBytes(img)
	if err != nil {
		t.Fatalf("ext4SizeBytes: %v", err)
	}
	if size > target {
		t.Fatalf("filesystem is %d bytes after shrink, larger than target %d", size, target)
	}

	// Second shrink to the same target: a no-op, not an error.
	if err := shrinkExt4(img, img, target); err != nil {
		t.Fatalf("idempotent shrinkExt4: %v", err)
	}
	size2, err := ext4SizeBytes(img)
	if err != nil {
		t.Fatalf("ext4SizeBytes (2): %v", err)
	}
	if size2 != size {
		t.Fatalf("second shrink changed size: %d -> %d", size, size2)
	}
}

func TestShrinkExt4RefusesWhenDataDoesNotFit(t *testing.T) {
	requireExt4Tools(t)
	img := makeExt4Image(t, 64<<20, 40<<20)
	if err := fsckExt4(img); err != nil {
		t.Fatalf("fsck: %v", err)
	}

	before, err := ext4SizeBytes(img)
	if err != nil {
		t.Fatalf("ext4SizeBytes before: %v", err)
	}

	// 40 MiB of data can't fit 16 MiB: shrink must refuse.
	if err := shrinkExt4(img, img, 16<<20); err == nil {
		t.Fatal("shrinkExt4 shrank below the data in use instead of refusing")
	}

	after, err := ext4SizeBytes(img)
	if err != nil {
		t.Fatalf("ext4SizeBytes after: %v", err)
	}
	if after != before {
		t.Fatalf("refused shrink still resized the filesystem: %d -> %d", before, after)
	}
}
