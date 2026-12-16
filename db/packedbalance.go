package db

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/bits"
	"sort"

	vlq "github.com/bsm/go-vlq"
	"github.com/golang/glog"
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
	// order is the list order once an entry was inserted in the middle, ids below len(off)-1 are stored entries,
	// the others index extra. Before that the list is the stored entries followed by extra.
	order []uint32
	// mapOn mirrors a non-empty AddrBalance.utxosMap, which decides how the unpacked path looks up a spent utxo
	mapOn bool
	// idx answers firstIndex after packedIndexAfterLookups linear lookups; it is dropped when positions shift
	idx     *packedTxidIndex
	lookups int
	stats   packedStats
}

// packedIndexAfterLookups is the number of linear firstIndex lookups on one balance after which its txid index is
// built
var packedIndexAfterLookups = 32

// packedTxidIndex maps a txid prefix to the first list position with that prefix. The built part is two parallel
// slices sorted by prefix (12 bytes per distinct prefix, about 230 MiB for 20M distinct txids, a map would take
// about 40 bytes), prefixes first appended after the build go to the small added map.
type packedTxidIndex struct {
	prefixes []uint64
	pos      []uint32
	added    map[uint64]uint32
}

func (x *packedTxidIndex) Len() int { return len(x.prefixes) }
func (x *packedTxidIndex) Less(i, j int) bool {
	return x.prefixes[i] < x.prefixes[j] || x.prefixes[i] == x.prefixes[j] && x.pos[i] < x.pos[j]
}
func (x *packedTxidIndex) Swap(i, j int) {
	x.prefixes[i], x.prefixes[j] = x.prefixes[j], x.prefixes[i]
	x.pos[i], x.pos[j] = x.pos[j], x.pos[i]
}

func (x *packedTxidIndex) get(prefix uint64) (int, bool) {
	if i := sort.Search(len(x.prefixes), func(i int) bool { return x.prefixes[i] >= prefix }); i < len(x.prefixes) && x.prefixes[i] == prefix {
		return int(x.pos[i]), true
	}
	k, ok := x.added[prefix]
	return int(k), ok
}

// buildIndex indexes the first position of every txid prefix in the list. Entries of one tx are usually adjacent,
// so only the positions where the prefix changes are collected, counted first to allocate them once.
func (p *packedUtxos) buildIndex() {
	l := p.listLen()
	runs := 0
	var last uint64
	for k := 0; k < l; k++ {
		if pr := txidPrefix(p.txid(p.id(k))); k == 0 || pr != last {
			runs++
			last = pr
		}
	}
	x := &packedTxidIndex{prefixes: make([]uint64, 0, runs), pos: make([]uint32, 0, runs), added: make(map[uint64]uint32)}
	for k := 0; k < l; k++ {
		if pr := txidPrefix(p.txid(p.id(k))); k == 0 || pr != last {
			x.prefixes = append(x.prefixes, pr)
			x.pos = append(x.pos, uint32(k))
			last = pr
		}
	}
	sort.Sort(x)
	j := 0
	for i := range x.prefixes {
		if j == 0 || x.prefixes[j-1] != x.prefixes[i] {
			x.prefixes[j], x.pos[j] = x.prefixes[i], x.pos[i]
			j++
		}
	}
	x.prefixes, x.pos = x.prefixes[:j], x.pos[:j]
	p.idx = x
	p.stats.indexes++
}

// dropIndex is called when list positions shift, the index is rebuilt after further lookups
func (p *packedUtxos) dropIndex() {
	p.idx = nil
	p.lookups = 0
}

type packedStats struct {
	appends    int // entries added at the end, including disconnect inserts which end up there
	spends     int // utxos marked as spent
	notFound   int // spends of a utxo that was not found, including quirkStops
	quirkStops int // spends not found because the indexed lookup stopped at another tx with the same vout
	inserts    int // disconnect inserts in the middle of the list
	indexes    int // txid indexes built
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
		mapOn:   len(off)-1 >= 16,
	}, true
}

// count returns the number of entries, stored and added, live and spent
func (p *packedUtxos) count() int {
	return len(p.off) - 1 + len(p.extra)
}

// liveCount returns the number of entries that are not spent, which is the number of entries of the stored record
func (p *packedUtxos) liveCount() int {
	n := p.stored()
	for _, w := range p.spent {
		n -= bits.OnesCount64(w)
	}
	for i := range p.extra {
		if p.extra[i].Vout >= 0 {
			n++
		}
	}
	return n
}

func (p *packedUtxos) isSpent(i int) bool {
	return p.spent[i>>6]&(1<<(uint(i)&63)) != 0
}

func (p *packedUtxos) stored() int {
	return len(p.off) - 1
}

// listLen returns the length of the virtual list, which is the unpacked Utxos slice of the same balance
func (p *packedUtxos) listLen() int {
	if p.order != nil {
		return len(p.order)
	}
	return p.count()
}

// id returns the id of the entry at position k of the list
func (p *packedUtxos) id(k int) int {
	if p.order != nil {
		return int(p.order[k])
	}
	return k
}

func (p *packedUtxos) txid(id int) []byte {
	if n := p.stored(); id >= n {
		return p.extra[id-n].BtxID
	}
	o := p.off[id]
	return p.raw[o : o+uint32(p.txidLen)]
}

// vout returns the vout of the entry, -1 if it is spent, like Utxo.Vout in the unpacked list
func (p *packedUtxos) vout(id int) int32 {
	if n := p.stored(); id >= n {
		return p.extra[id-n].Vout
	}
	if p.isSpent(id) {
		return -1
	}
	v, _ := unpackVaruint(p.raw[p.off[id]+uint32(p.txidLen):])
	return int32(v)
}

func (p *packedUtxos) height(id int) uint32 {
	if n := p.stored(); id >= n {
		return p.extra[id-n].Height
	}
	b := p.raw[p.off[id]+uint32(p.txidLen):]
	_, l := unpackVaruint(b)
	h, _ := unpackVaruint(b[l:])
	return uint32(h)
}

func (p *packedUtxos) live(id int) bool {
	if n := p.stored(); id >= n {
		return p.extra[id-n].Vout >= 0
	}
	return !p.isSpent(id)
}

func (p *packedUtxos) markSpent(id int) {
	if n := p.stored(); id >= n {
		p.extra[id-n].Vout = -1
		return
	}
	p.spent[id>>6] |= 1 << (uint(id) & 63)
}

// txidPrefix returns the first 8 bytes of txid for a fast comparison before bytes.Equal
func txidPrefix(txid []byte) uint64 {
	if len(txid) < 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(txid)
}

func (p *packedUtxos) txidEqual(id int, txid []byte, prefix uint64) bool {
	t := p.txid(id)
	return txidPrefix(t) == prefix && bytes.Equal(t, txid)
}

// firstIndex returns the first position of txid in the list, spent entries included, or -1. It is the value
// utxosMap holds for txid while the map is in use.
func (p *packedUtxos) firstIndex(txid []byte, prefix uint64) int {
	start := 0
	if p.idx == nil {
		p.lookups++
		if p.lookups > packedIndexAfterLookups {
			p.buildIndex()
		}
	}
	if p.idx != nil {
		f, ok := p.idx.get(prefix)
		if !ok {
			// every position of txid has its prefix
			return -1
		}
		if p.txidEqual(p.id(f), txid, prefix) {
			return f
		}
		// another txid with the same prefix comes first, txid cannot be before it
		start = f + 1
	}
	l := p.listLen()
	for k := start; k < l; k++ {
		if p.txidEqual(p.id(k), txid, prefix) {
			return k
		}
	}
	return -1
}

// add appends u like AddrBalance.addUtxo, the utxo index is in use from 16 entries on
func (p *packedUtxos) add(u *Utxo) {
	id := p.count()
	p.extra = append(p.extra, *u)
	if p.order != nil {
		p.order = append(p.order, uint32(id))
	}
	if p.idx != nil {
		pr := txidPrefix(u.BtxID)
		if _, ok := p.idx.get(pr); !ok {
			p.idx.added[pr] = uint32(p.listLen() - 1)
		}
	}
	p.mapOn = p.listLen() >= 16
	p.stats.appends++
}

// spend marks btxID:vout as spent with the same lookup as AddrBalance.markUtxoAsSpent and reports whether it was
// found. With the utxo index in use the unpacked path scans from the first entry of btxID and gives up at the
// first entry with the same vout, even if it belongs to another tx; that outcome is reproduced here.
func (p *packedUtxos) spend(btxID []byte, vout int32) bool {
	prefix := txidPrefix(btxID)
	l := p.listLen()
	if p.mapOn {
		if f := p.firstIndex(btxID, prefix); f >= 0 {
			for k := f; k < l; k++ {
				id := p.id(k)
				if p.vout(id) == vout {
					if p.txidEqual(id, btxID, prefix) {
						p.markSpent(id)
						p.stats.spends++
						return true
					}
					p.stats.quirkStops++
					glog.Warningf("packed balance: utxo %s:%d lookup stopped at another tx with the same vout (same outcome as unpacked path)", hex.EncodeToString(btxID), vout)
					break
				}
			}
		}
	} else {
		for k := 0; k < l; k++ {
			id := p.id(k)
			if p.txidEqual(id, btxID, prefix) && p.vout(id) == vout {
				p.markSpent(id)
				p.stats.spends++
				return true
			}
		}
	}
	p.stats.notFound++
	return false
}

// insertDisconnect adds u like AddrBalance.addUtxoInDisconnect: after the entries of the same tx with a vout not
// above u.Vout, which drops the utxo index, or at the end if the tx is not in the list or its entries run to the end
func (p *packedUtxos) insertDisconnect(u *Utxo) {
	prefix := txidPrefix(u.BtxID)
	if f := p.firstIndex(u.BtxID, prefix); f >= 0 {
		l := p.listLen()
		for k := f; k < l; k++ {
			id := p.id(k)
			if p.vout(id) > u.Vout || !p.txidEqual(id, u.BtxID, prefix) {
				p.insertAt(k, u)
				p.mapOn = false
				p.stats.inserts++
				return
			}
		}
	}
	p.add(u)
}

func (p *packedUtxos) insertAt(k int, u *Utxo) {
	p.dropIndex()
	if p.order == nil {
		c := p.count()
		p.order = make([]uint32, c, c+c/16+16)
		for i := range p.order {
			p.order[i] = uint32(i)
		}
	}
	id := p.count()
	p.extra = append(p.extra, *u)
	p.order = append(p.order, 0)
	copy(p.order[k+1:], p.order[k:])
	p.order[k] = uint32(id)
}

type packedHeightOrder struct {
	order   []uint32
	heights []uint32
}

func (s *packedHeightOrder) Len() int           { return len(s.order) }
func (s *packedHeightOrder) Less(i, j int) bool { return s.heights[i] < s.heights[j] }
func (s *packedHeightOrder) Swap(i, j int) {
	s.order[i], s.order[j] = s.order[j], s.order[i]
	s.heights[i], s.heights[j] = s.heights[j], s.heights[i]
}

// compactForDisconnect drops the spent entries and stable sorts the rest by height, like storeBalancesDisconnect
// does with the unpacked list. The balance is only stored afterwards, the lookup state is not maintained.
func (p *packedUtxos) compactForDisconnect() {
	p.dropIndex()
	l := p.listLen()
	sorted := true
	var last uint32
	first := true
	for k := 0; k < l; k++ {
		id := p.id(k)
		if !p.live(id) {
			continue
		}
		h := p.height(id)
		if !first && h < last {
			sorted = false
			break
		}
		last, first = h, false
	}
	if sorted {
		// spent entries are skipped on emit, only an explicit order needs them removed
		if p.order != nil {
			o := p.order[:0]
			for _, id := range p.order {
				if p.live(int(id)) {
					o = append(o, id)
				}
			}
			p.order = o
		}
		return
	}
	s := packedHeightOrder{order: make([]uint32, 0, l), heights: make([]uint32, 0, l)}
	for k := 0; k < l; k++ {
		id := p.id(k)
		if p.live(id) {
			s.order = append(s.order, uint32(id))
			s.heights = append(s.heights, p.height(id))
		}
	}
	sort.Stable(&s)
	p.order = s.order
}

func (p *packedUtxos) appendExtra(buf []byte, u *Utxo, varBuf []byte) []byte {
	buf = append(buf, u.BtxID...)
	l := packVaruint(uint(u.Vout), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packVaruint(uint(u.Height), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&u.ValueSat, varBuf)
	return append(buf, varBuf[:l]...)
}

// appendPacked emits the record like packAddrBalance would for the equivalent unpacked balance: the header
// from ab and the live entries in list order, stored entries copied verbatim, added ones encoded.
func (p *packedUtxos) appendPacked(ab *AddrBalance, buf, varBuf []byte) []byte {
	buf = buf[:0]
	if need := len(p.raw) + 3*vlq.MaxLen64 + len(p.extra)*(p.txidLen+2*vlq.MaxLen32+maxPackedBigintBytes); cap(buf) < need {
		buf = make([]byte, 0, need)
	}
	l := packVaruint(uint(ab.Txs), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.SentSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	l = packBigint(&ab.BalanceSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	n := p.stored()
	if p.order == nil {
		// copy runs of live stored entries at once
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
			if u := &p.extra[i]; u.Vout >= 0 {
				buf = p.appendExtra(buf, u, varBuf)
			}
		}
		return buf
	}
	for k := 0; k < len(p.order); {
		id := int(p.order[k])
		if id >= n {
			if u := &p.extra[id-n]; u.Vout >= 0 {
				buf = p.appendExtra(buf, u, varBuf)
			}
			k++
			continue
		}
		if p.isSpent(id) {
			k++
			continue
		}
		// copy runs of consecutive live stored entries at once
		j := id + 1
		k++
		for k < len(p.order) && int(p.order[k]) == j && j < n && !p.isSpent(j) {
			j++
			k++
		}
		buf = append(buf, p.raw[p.off[id]:p.off[j]]...)
	}
	return buf
}
