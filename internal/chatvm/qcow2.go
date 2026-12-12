package chatvm

// A minimal qcow2 (version 3) writer and header reader, built from QEMU's
// docs/interop/qcow2.rst, so that disk images need neither qemu-img nor an
// external dependency.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	qcow2Magic         = 0x514649fb // "QFI\xfb"
	qcow2Version       = 3
	qcow2HeaderLen     = 104 // v3 header without the optional compression_type field
	qcow2ClusterBits   = 16  // 64 KiB clusters
	qcow2ClusterSize   = 1 << qcow2ClusterBits
	qcow2RefcountOrder = 4 // 16-bit refcounts
	qcow2MaxBackingLen = 1023

	qcow2ExtEnd           = 0x00000000
	qcow2ExtBackingFormat = 0xE2792ACA

	qcow2MinSize = 1 << 20 // 1 MiB
	qcow2MaxSize = 2 << 40 // 2 TiB

	// Fixed metadata layout: header, refcount table, refcount block, L1 table.
	qcow2RefTableCluster = 1
	qcow2RefBlockCluster = 2
	qcow2L1Cluster       = 3
)

// qcow2L1Size is the number of L1 entries for a virtual size: each L1 entry
// points at one L2 table, which maps cluster_size/8 data clusters.
func qcow2L1Size(size int64) int64 {
	perL2 := int64(qcow2ClusterSize) * (qcow2ClusterSize / 8)
	return (size + perL2 - 1) / perL2
}

// qcow2Image builds the whole image (all metadata clusters) in memory.
func qcow2Image(size int64, backing, backingFormat string) ([]byte, error) {
	if size%512 != 0 || size < qcow2MinSize || size > qcow2MaxSize {
		return nil, fmt.Errorf("qcow2: size %d must be a multiple of 512 between %d and %d bytes", size, int64(qcow2MinSize), int64(qcow2MaxSize))
	}
	if backing == "" && backingFormat != "" {
		return nil, errors.New("qcow2: backing format given without a backing file")
	}
	if backing != "" {
		if backingFormat != "raw" && backingFormat != "qcow2" {
			return nil, fmt.Errorf("qcow2: backing format %q must be raw or qcow2", backingFormat)
		}
		if len(backing) > qcow2MaxBackingLen {
			return nil, fmt.Errorf("qcow2: backing file name is %d bytes, at most %d allowed", len(backing), qcow2MaxBackingLen)
		}
	}

	l1Size := qcow2L1Size(size)
	l1Clusters := (l1Size*8 + qcow2ClusterSize - 1) / qcow2ClusterSize
	nClusters := qcow2L1Cluster + l1Clusters
	// One refcount block covers cluster_size*8/refcount_bits clusters; with
	// the 2 TiB cap the L1 table is a single cluster, far below that.
	if nClusters > qcow2ClusterSize*8/(1<<qcow2RefcountOrder) {
		return nil, errors.New("qcow2: metadata exceeds one refcount block")
	}

	img := make([]byte, nClusters*qcow2ClusterSize)
	be := binary.BigEndian

	// Header extensions, end marker, then the backing file name, all in cluster 0.
	ext := img[qcow2HeaderLen:qcow2ClusterSize]
	off := 0
	if backing != "" {
		n := len(backingFormat)
		if off+8+qcow2Pad8(n)+8+len(backing) > len(ext) {
			return nil, errors.New("qcow2: header does not fit in the first cluster")
		}
		be.PutUint32(ext[off:], qcow2ExtBackingFormat)
		be.PutUint32(ext[off+4:], uint32(n))
		copy(ext[off+8:], backingFormat)
		off += 8 + qcow2Pad8(n)
	}
	be.PutUint32(ext[off:], qcow2ExtEnd) // type 0, length 0
	be.PutUint32(ext[off+4:], 0)
	off += 8
	var backingOffset uint64
	if backing != "" {
		backingOffset = uint64(qcow2HeaderLen + off)
		copy(ext[off:], backing)
	}

	h := img[:qcow2HeaderLen]
	be.PutUint32(h[0:], qcow2Magic)
	be.PutUint32(h[4:], qcow2Version)
	be.PutUint64(h[8:], backingOffset)
	be.PutUint32(h[16:], uint32(len(backing)))
	be.PutUint32(h[20:], qcow2ClusterBits)
	be.PutUint64(h[24:], uint64(size))
	be.PutUint32(h[32:], 0) // crypt_method: none
	be.PutUint32(h[36:], uint32(l1Size))
	be.PutUint64(h[40:], qcow2L1Cluster*qcow2ClusterSize)
	be.PutUint64(h[48:], qcow2RefTableCluster*qcow2ClusterSize)
	be.PutUint32(h[56:], 1) // refcount_table_clusters
	// nb_snapshots, snapshots_offset and the three feature bitmaps stay 0.
	be.PutUint32(h[96:], qcow2RefcountOrder)
	be.PutUint32(h[100:], qcow2HeaderLen)

	// The refcount table's first entry points at the only refcount block,
	// which gives every metadata cluster a refcount of 1.
	be.PutUint64(img[qcow2RefTableCluster*qcow2ClusterSize:], qcow2RefBlockCluster*qcow2ClusterSize)
	block := img[qcow2RefBlockCluster*qcow2ClusterSize:]
	for c := int64(0); c < nClusters; c++ {
		be.PutUint16(block[2*c:], 1)
	}
	// The L1 table stays all zero: nothing is allocated.
	return img, nil
}

func qcow2Pad8(n int) int { return (n + 7) &^ 7 }

// CreateQcow2 makes path (new file, mode 0600, fails if it exists) an empty qcow2 v3 image of
// virtual size size bytes (a multiple of 512, at least 1 MiB, at most 2 TiB), cluster size 64 KiB,
// refcount order 4 (16-bit refcounts), no encryption, no compression, no extended L2.
// With backing != "" the image is an overlay: the header names the backing file (stored
// exactly as given; callers pass an absolute path) and a "backing file format" header
// extension (0xE2792ACA) records backingFormat ("raw" or "qcow2", required when backing is set).
// The file is written then fsynced; on any error the partial file is removed.
func CreateQcow2(path string, size int64, backing, backingFormat string) (err error) {
	img, err := qcow2Image(size, backing, backingFormat)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	// Only a file created here is removed on failure.
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(path)
		}
	}()
	if _, err = f.Write(img); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

// Qcow2Info reads back what CreateQcow2 wrote, for checks: virtual size, cluster bits, and the
// backing file name and format (empty without). It validates the magic and version 3.
func Qcow2Info(path string) (size int64, clusterBits int, backing, backingFormat string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, "", "", err
	}
	defer f.Close()

	h := make([]byte, qcow2HeaderLen)
	if _, err := io.ReadFull(f, h); err != nil {
		return 0, 0, "", "", fmt.Errorf("qcow2: reading header: %w", err)
	}
	be := binary.BigEndian
	if be.Uint32(h[0:]) != qcow2Magic {
		return 0, 0, "", "", errors.New("qcow2: bad magic")
	}
	if v := be.Uint32(h[4:]); v != qcow2Version {
		return 0, 0, "", "", fmt.Errorf("qcow2: version %d, want 3", v)
	}
	bits := be.Uint32(h[20:])
	if bits < 9 || bits > 21 {
		return 0, 0, "", "", fmt.Errorf("qcow2: invalid cluster bits %d", bits)
	}
	vsize := be.Uint64(h[24:])
	if vsize > 1<<62 {
		return 0, 0, "", "", fmt.Errorf("qcow2: invalid size %d", vsize)
	}
	hlen := be.Uint32(h[100:])
	if hlen < qcow2HeaderLen || hlen%8 != 0 {
		return 0, 0, "", "", fmt.Errorf("qcow2: invalid header length %d", hlen)
	}

	// Header, extensions and backing file name all live in cluster 0.
	c0 := make([]byte, 1<<bits)
	n, err := io.ReadFull(f, c0[qcow2HeaderLen:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, 0, "", "", fmt.Errorf("qcow2: reading first cluster: %w", err)
	}
	copy(c0, h)
	c0 = c0[:qcow2HeaderLen+n]

	// Extensions start right after the header and end at the type-0 marker.
	// Lengths are compared as unsigned values before any int conversion.
	for off := uint64(hlen); ; {
		if off+8 > uint64(len(c0)) {
			return 0, 0, "", "", errors.New("qcow2: header extensions run past the first cluster")
		}
		typ, l := be.Uint32(c0[off:]), uint64(be.Uint32(c0[off+4:]))
		if typ == qcow2ExtEnd {
			break
		}
		if l > uint64(len(c0))-off-8 {
			return 0, 0, "", "", errors.New("qcow2: header extension runs past the first cluster")
		}
		if typ == qcow2ExtBackingFormat {
			backingFormat = string(c0[off+8 : off+8+l])
		}
		off += 8 + uint64(qcow2Pad8(int(l)))
	}

	if bo, bl := be.Uint64(h[8:]), uint64(be.Uint32(h[16:])); bo != 0 {
		if bl > qcow2MaxBackingLen || bo > uint64(len(c0)) || bl > uint64(len(c0))-bo {
			return 0, 0, "", "", errors.New("qcow2: invalid backing file name location")
		}
		backing = string(c0[bo : bo+bl])
	}
	return int64(vsize), int(bits), backing, backingFormat, nil
}
