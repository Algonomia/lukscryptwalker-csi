package luks

import "testing"

// Constructed (not captured) `cryptsetup status`. Two forms (newer cryptsetup
// annotates the numbers); the "sector size:" line must not shadow "size:".
const sampleLUKSStatus = `/dev/mapper/luks-vfs-cache is active and is in use.
  type:    LUKS2
  cipher:  aes-xts-plain64
  keysize: 512 bits
  key location: keyring
  device:  /dev/loop7
  loop:    /var/lib/lukscrypt-vfs-cache/vfs-cache.luks
  sector size:  512
  offset:  32768 sectors
  size:    41910272 sectors
  mode:    read/write
`

const sampleLUKSStatusAnnotated = `/dev/mapper/luks-vfs-cache is active.
  type:    LUKS2
  cipher:  aes-xts-plain64
  device:  /dev/loop7
  sector size:  512
  offset:  32768 [512-byte units] (16777216 [bytes])
  size:    41910272 [512-byte units] (21458059264 [bytes])
  mode:    read/write
`

func TestParseLUKSStatus(t *testing.T) {
	for name, out := range map[string]string{"plain": sampleLUKSStatus, "annotated": sampleLUKSStatusAnnotated} {
		t.Run(name, func(t *testing.T) {
			st, err := parseLUKSStatus(out, "luks-vfs-cache")
			if err != nil {
				t.Fatalf("parseLUKSStatus: %v", err)
			}
			if st.OffsetSectors != 32768 {
				t.Errorf("offset: got %d, want 32768", st.OffsetSectors)
			}
			if st.SizeSectors != 41910272 {
				t.Errorf("size: got %d, want 41910272 (did it grab 'sector size: 512'?)", st.SizeSectors)
			}
			if st.BackingDevice != "/dev/loop7" {
				t.Errorf("device: got %q, want /dev/loop7", st.BackingDevice)
			}
		})
	}
}

func TestParseLUKSStatusMissingSizeErrors(t *testing.T) {
	if _, err := parseLUKSStatus("  offset:  32768 sectors\n", "m"); err == nil {
		t.Fatal("expected an error when the payload size line is absent")
	}
}
