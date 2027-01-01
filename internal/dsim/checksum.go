package dsim

import "fmt"

// CheckNode is a GC-managed object carrying mixed pointer and scalar fields
// protected by an end-to-end 64-bit checksum. Any premature reclamation,
// missed write barrier, dangling pointer, or word corruption across forced
// concurrent GC cycles fails Verify immediately.
type CheckNode struct {
	ID         uint64
	Generation uint64
	Tag        uint64
	Payload    [6]uint64
	Checksum   uint64
	Next       *CheckNode
	Peer       *CheckNode
	Bytes      []byte
	Label      string
}

// Mix64 computes a deterministic 64-bit SplitMix64 avalanche.
func Mix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// NextRand advances a local deterministic PRNG state.
func NextRand(state *uint64) uint64 {
	x := *state
	if x == 0 {
		x = 0x2545f4914f6cdd1d
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	*state = x
	return x * 0x2545f4914f6cdd1d
}

// NewCheckNode allocates a fresh checksummed CheckNode with deterministic
// scalar words, byte slice, and string contents.
func NewCheckNode(id, gen, tag uint64) *CheckNode {
	n := &CheckNode{
		ID:         id,
		Generation: gen,
		Tag:        tag,
	}
	n.fillContents()
	return n
}

func (n *CheckNode) fillContents() {
	base := Mix64(n.ID ^ (n.Generation * 0x9e3779b97f4a7c15) ^ (n.Tag * 0x517cc1b727220a95))
	var sum uint64 = 14695981039346656037
	sum = (sum ^ n.ID) * 1099511628211
	sum = (sum ^ n.Generation) * 1099511628211
	sum = (sum ^ n.Tag) * 1099511628211
	for i := range n.Payload {
		v := Mix64(base + uint64(i+1)*0x9e3779b97f4a7c15)
		n.Payload[i] = v
		sum = (sum ^ v) * 1099511628211
	}
	blen := 16 + int(base&31)
	buf := make([]byte, blen)
	for i := 0; i < blen; i++ {
		b := byte(Mix64(base+uint64(i)) & 0xFF)
		buf[i] = b
		sum = (sum ^ uint64(b)) * 1099511628211
	}
	n.Bytes = buf
	n.Label = string(buf[:16])
	n.Checksum = sum
}

// Mutate updates n's generation, scalar/slice/string payloads, and Peer/Next
// pointer edges in place to exercise hybrid write barriers under concurrent mark.
func (n *CheckNode) Mutate(peer, next *CheckNode) {
	n.Generation++
	n.Peer = peer
	n.Next = next
	n.fillContents()
}

// Verify checks every scalar word, byte slice element, string header/bytes,
// and checksum of n, plus shallow integrity of reachable Peer/Next links.
func (n *CheckNode) Verify(depth int) error {
	if n == nil {
		return fmt.Errorf("nil CheckNode")
	}
	base := Mix64(n.ID ^ (n.Generation * 0x9e3779b97f4a7c15) ^ (n.Tag * 0x517cc1b727220a95))
	var sum uint64 = 14695981039346656037
	sum = (sum ^ n.ID) * 1099511628211
	sum = (sum ^ n.Generation) * 1099511628211
	sum = (sum ^ n.Tag) * 1099511628211
	for i := range n.Payload {
		want := Mix64(base + uint64(i+1)*0x9e3779b97f4a7c15)
		if n.Payload[i] != want {
			return fmt.Errorf("node id=%d gen=%d payload[%d] corrupted: got=0x%x want=0x%x",
				n.ID, n.Generation, i, n.Payload[i], want)
		}
		sum = (sum ^ n.Payload[i]) * 1099511628211
	}
	wantLen := 16 + int(base&31)
	if len(n.Bytes) != wantLen {
		return fmt.Errorf("node id=%d gen=%d bytes len=%d want=%d", n.ID, n.Generation, len(n.Bytes), wantLen)
	}
	for i := 0; i < wantLen; i++ {
		wantB := byte(Mix64(base+uint64(i)) & 0xFF)
		if n.Bytes[i] != wantB {
			return fmt.Errorf("node id=%d gen=%d bytes[%d]=0x%x want=0x%x", n.ID, n.Generation, i, n.Bytes[i], wantB)
		}
		sum = (sum ^ uint64(n.Bytes[i])) * 1099511628211
	}
	if len(n.Label) != 16 {
		return fmt.Errorf("node id=%d gen=%d label len=%d want=16", n.ID, n.Generation, len(n.Label))
	}
	for i := 0; i < 16; i++ {
		if n.Label[i] != n.Bytes[i] {
			return fmt.Errorf("node id=%d gen=%d label[%d]=0x%x != bytes[%d]=0x%x",
				n.ID, n.Generation, i, n.Label[i], i, n.Bytes[i])
		}
	}
	if n.Checksum != sum {
		return fmt.Errorf("node id=%d gen=%d checksum mismatch: got=0x%x want=0x%x",
			n.ID, n.Generation, n.Checksum, sum)
	}
	if depth > 0 {
		if n.Peer != nil && n.Peer != n {
			if err := n.Peer.Verify(depth - 1); err != nil {
				return fmt.Errorf("peer of id=%d: %w", n.ID, err)
			}
		}
		if n.Next != nil && n.Next != n {
			if err := n.Next.Verify(depth - 1); err != nil {
				return fmt.Errorf("next of id=%d: %w", n.ID, err)
			}
		}
	}
	return nil
}
