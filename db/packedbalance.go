package db

import (
	"math"

	vlq "github.com/bsm/go-vlq"
)

// packedUtxos keeps the UTXO list of a very large address balance record in its packed form instead of one
// Utxo object per entry. Entries are located through off, spent entries are marked in a bitset and entries added
// later are kept in extra. The record is only ever emitted back by copying the stored entry bytes verbatim, which
// is why loading accepts only records whose entries re-encode to exactly the same bytes.
type packedUtxos struct {
	txidLen int
	raw     []byte   // record body after the header, owned by packedUtxos
	off     []uint32 // n+1 entry boundaries in raw, entry i is raw[off[i]:off[i+1]]
	spent   []uint64 // bitset over the stored entries
	extra   []Utxo   // entries appended after the stored ones, Vout < 0 marks a spent entry
}

// canonicalVaruint returns the length of the varuint at the start of b, or 0 if b does not start with a varuint
// that packVaruint would produce for a value not above max. At most 5 bytes are accepted, so decoding cannot wrap
// around 64 bits, and the encoding is the shortest one iff re-encoding the value gives the same length.
func canonicalVaruint(b []byte, max uint) int {
	v, n := unpackVaruint(b)
	if n <= 0 || n > vlq.MaxLen32 || v > max {
		return 0
	}
	var tmp [vlq.MaxLen64]byte
	if packVaruint(v, tmp[:]) != n {
		return 0
	}
	return n
}

// canonicalBigint returns the length of the packed bigint at the start of b, or 0 if b does not start with one
// that packBigint would produce: complete, without a leading zero byte and not truncated.
func canonicalBigint(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := int(b[0])
	if n > maxPackedBigintBytes-1 || n+1 > len(b) || (n > 0 && b[1] == 0) {
		return 0
	}
	return n + 1
}

// newPackedUtxos indexes the entries of body, the record after its header, which unpackAddrBalance would load.
// It takes ownership of body. ok is false if some entry would not be reproduced byte for byte by packAddrBalance,
// the caller then has to use the unpacked representation.
func newPackedUtxos(body []byte, txidLen int) (p *packedUtxos, ok bool) {
	if txidLen <= 0 || uint64(len(body)) > math.MaxUint32 {
		return nil, false
	}
	minEntry := txidLen + 3
	off := make([]uint32, 1, len(body)/minEntry+1)
	l := 0
	// same condition as in unpackAddrBalance, shorter trailing bytes are not entries
	for len(body)-l >= minEntry {
		e := l + txidLen
		n := canonicalVaruint(body[e:], math.MaxInt32)
		if n == 0 {
			return nil, false
		}
		e += n
		n = canonicalVaruint(body[e:], math.MaxUint32)
		if n == 0 {
			return nil, false
		}
		e += n
		n = canonicalBigint(body[e:])
		if n == 0 {
			return nil, false
		}
		l = e + n
		off = append(off, uint32(l))
	}
	return &packedUtxos{
		txidLen: txidLen,
		raw:     body,
		off:     off,
		spent:   make([]uint64, (len(off)-1+63)/64),
	}, true
}

// count returns the number of entries, stored and added, live and spent
func (p *packedUtxos) count() int {
	return len(p.off) - 1 + len(p.extra)
}

func (p *packedUtxos) isSpent(i int) bool {
	return p.spent[i>>6]&(1<<(uint(i)&63)) != 0
}

// appendPacked emits the record like packAddrBalance would for the equivalent unpacked balance: the header
// from ab, the live stored entries copied verbatim and then the live added entries.
func (p *packedUtxos) appendPacked(ab *AddrBalance, buf, varBuf []byte) []byte {
	buf = buf[:0]
	if need := len(p.raw) + 3*vlq.MaxLen64; cap(buf) < need {
		buf = make([]byte, 0, need)
	}
	l := packVaruint(uint(ab.Txs), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.SentSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.BalanceSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	// copy runs of live stored entries at once
	n := len(p.off) - 1
	for i := 0; i < n; {
		if p.isSpent(i) {
			i++
			continue
		}
		j := i + 1
		for j < n && !p.isSpent(j) {
			j++
		}
		buf = append(buf, p.raw[p.off[i]:p.off[j]]...)
		i = j
	}
	for i := range p.extra {
		u := &p.extra[i]
		if u.Vout >= 0 {
			buf = append(buf, u.BtxID...)
			l = packVaruint(uint(u.Vout), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = packVaruint(uint(u.Height), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = packBigint(&u.ValueSat, varBuf)
			buf = append(buf, varBuf[:l]...)
		}
	}
	return buf
}
