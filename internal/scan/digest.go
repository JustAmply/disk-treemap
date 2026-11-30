package scan

import (
	"crypto/sha256"
	"encoding/binary"
)

type scannedNode struct {
	sizeBytes       int64
	count           int64
	allocatedBytes  int64
	allocationKnown bool
	digest          [sha256.Size]byte
}

func emitScannedNode(emit NodeCallback, node NodeRecord, count int64) (scannedNode, error) {
	// These are the fields used by the snapshot comparison. Raw names and
	// fixed-width fields keep the encoding independent of path or scan order.
	var metadata [128]byte
	metadata[0] = 'f'
	if node.Kind == "dir" {
		metadata[0] = 'd'
	}
	binary.LittleEndian.PutUint64(metadata[1:9], uint64(node.SizeBytes))
	binary.LittleEndian.PutUint64(metadata[9:17], uint64(node.MtimeUnix))
	binary.LittleEndian.PutUint64(metadata[17:25], uint64(len(node.Name)))
	payload := append(metadata[:25], node.Name...)
	if node.DescendantDigest != nil {
		payload = append(payload, node.DescendantDigest[:]...)
	}
	result := scannedNode{sizeBytes: node.SizeBytes, count: count, digest: sha256.Sum256(payload)}
	if node.AllocatedBytes != nil {
		result.allocationKnown = true
		result.allocatedBytes = *node.AllocatedBytes
	}
	if err := emit(node); err != nil {
		return scannedNode{}, err
	}
	return result, nil
}

func summarizeChildren(children []scannedNode) scannedNode {
	h := sha256.New()
	result := scannedNode{allocationKnown: allocationSupported()}
	for i := range children {
		if child := &children[i]; child.count != 0 {
			result.sizeBytes += child.sizeBytes
			result.count += child.count
			result.allocatedBytes += child.allocatedBytes
			result.allocationKnown = result.allocationKnown && child.allocationKnown
			h.Write(child.digest[:])
		}
	}
	h.Sum(result.digest[:0])
	return result
}
