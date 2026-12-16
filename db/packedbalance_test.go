//go:build unittest

package db

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/linxGnu/grocksdb"
	"github.com/trezor/blockbook/bchain"
)

const packedTestTxidLen = 32

func packedTestUtxos(n int, mod func(i int, u *Utxo)) []Utxo {
	utxos := make([]Utxo, n)
	for i := range utxos {
		txid := make([]byte, packedTestTxidLen)
		txid[0] = byte(i)
		txid[1] = byte(i >> 8)
		txid[31] = 0xAA
		utxos[i] = Utxo{BtxID: txid, Vout: int32(i % 7), Height: uint32(1000 + i), ValueSat: *big.NewInt(int64(i)*1000 + 1)}
		if mod != nil {
			mod(i, &utxos[i])
		}
	}
	return utxos
}

func splitPackedTestRecord(rec []byte) (hdr *AddrBalance, body []byte) {
	txs, l := unpackVaruint(rec)
	sentSat, sl := unpackBigint(rec[l:])
	balanceSat, bl := unpackBigint(rec[l+sl:])
	return &AddrBalance{Txs: uint32(txs), SentSat: sentSat, BalanceSat: balanceSat}, rec[l+sl+bl:]
}

func Test_newPackedUtxos_roundTrip(t *testing.T) {
	huge, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	tests := []struct {
		name  string
		utxos []Utxo
		extra []byte
	}{
		{name: "empty"},
		{name: "one", utxos: packedTestUtxos(1, nil)},
		{name: "fifteen", utxos: packedTestUtxos(15, nil)},
		{name: "sixteen", utxos: packedTestUtxos(16, nil)},
		{name: "three-hundred", utxos: packedTestUtxos(300, nil)},
		{name: "zero-value", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.Vout = 0; u.Height = 0; u.ValueSat = *big.NewInt(0) })},
		{name: "value>2^64", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.ValueSat = *huge })},
		{name: "vout=MaxInt32", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.Vout = math.MaxInt32; u.Height = math.MaxUint32 })},
		{name: "trailing-garbage", utxos: packedTestUtxos(5, nil), extra: []byte{1, 2, 3}},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &AddrBalance{Txs: 77, SentSat: *big.NewInt(5000000), BalanceSat: *big.NewInt(1234), Utxos: tt.utxos}
			rec := append(packAddrBalance(src, nil, varBuf), tt.extra...)
			ab, err := unpackAddrBalance(rec, packedTestTxidLen, addressBalanceDetailUTXOIndexed)
			if err != nil {
				t.Fatal(err)
			}
			want := packAddrBalance(ab, nil, varBuf)
			hdr, body := splitPackedTestRecord(rec)
			p, ok := newPackedUtxos(append([]byte(nil), body...), packedTestTxidLen)
			if !ok {
				t.Fatal("newPackedUtxos rejected a canonical record")
			}
			if p.count() != len(tt.utxos) {
				t.Errorf("count() = %d, want %d", p.count(), len(tt.utxos))
			}
			if len(p.off) != len(tt.utxos)+1 {
				t.Errorf("len(off) = %d, want %d", len(p.off), len(tt.utxos)+1)
			}
			got := p.appendPacked(hdr, nil, varBuf)
			if !bytes.Equal(got, want) {
				t.Errorf("appendPacked = %x, want %x", got, want)
			}
			// via the packAddrBalance dispatch, reusing a dirty buffer
			hdr.packed = p
			got = packAddrBalance(hdr, make([]byte, 5, 1000), varBuf)
			if !bytes.Equal(got, want) {
				t.Errorf("packAddrBalance = %x, want %x", got, want)
			}
		})
	}
}

func Test_packedUtxos_emitSkipsSpentAndEmitsExtra(t *testing.T) {
	varBuf := make([]byte, maxPackedBigintBytes)
	utxos := packedTestUtxos(10, nil)
	src := &AddrBalance{Txs: 1, SentSat: *big.NewInt(1), BalanceSat: *big.NewInt(2), Utxos: utxos}
	hdr, body := splitPackedTestRecord(packAddrBalance(src, nil, varBuf))
	p, ok := newPackedUtxos(body, packedTestTxidLen)
	if !ok {
		t.Fatal("rejected")
	}
	for _, i := range []int{0, 3, 4, 9} {
		p.spent[i>>6] |= 1 << (uint(i) & 63)
	}
	add := packedTestUtxos(2, func(i int, u *Utxo) { u.BtxID[2] = 0x55 })
	spentExtra := add[1]
	spentExtra.Vout = -1
	p.extra = []Utxo{add[0], spentExtra}
	if p.count() != 12 {
		t.Errorf("count() = %d, want 12", p.count())
	}
	var live []Utxo
	for i, u := range utxos {
		if i != 0 && i != 3 && i != 4 && i != 9 {
			live = append(live, u)
		}
	}
	live = append(live, add[0])
	want := packAddrBalance(&AddrBalance{Txs: 1, SentSat: *big.NewInt(1), BalanceSat: *big.NewInt(2), Utxos: live}, nil, varBuf)
	if got := p.appendPacked(hdr, nil, varBuf); !bytes.Equal(got, want) {
		t.Errorf("appendPacked = %x, want %x", got, want)
	}
}

func Test_newPackedUtxos_rejectsNonCanonical(t *testing.T) {
	txid := make([]byte, packedTestTxidLen)
	valid := append(append([]byte(nil), txid...), 0x01, 0x02, 0x01, 0x05) // vout 1, height 2, value 5
	entry := func(vout, height, value []byte) []byte {
		b := append([]byte(nil), txid...)
		b = append(b, vout...)
		b = append(b, height...)
		return append(b, value...)
	}
	vu := func(v uint) []byte {
		b := make([]byte, 10)
		return b[:packVaruint(v, b)]
	}
	tests := []struct {
		name string
		body []byte
	}{
		{"vout-redundant-continuation", append(append([]byte(nil), valid...), entry([]byte{0x80, 0x05}, vu(1), []byte{1, 5})...)},
		{"height-redundant-continuation", entry(vu(1), []byte{0x80, 0x05}, []byte{1, 5})},
		{"bigint-leading-zero", entry(vu(1), vu(2), []byte{0x02, 0x00, 0x05})},
		{"bigint-zero-with-length", entry(vu(1), vu(2), []byte{0x01, 0x00})},
		{"bigint-too-long", entry(vu(1), vu(2), append([]byte{249}, bytes.Repeat([]byte{1}, 249)...))},
		{"vout-above-MaxInt32", entry(vu(math.MaxInt32+1), vu(2), []byte{1, 5})},
		{"height-above-MaxUint32", entry(vu(1), vu(math.MaxUint32+1), []byte{1, 5})},
		{"varuint-overflow-10-bytes", entry(bytes.Repeat([]byte{0xFF}, 10), vu(2), []byte{1, 5})},
		{"truncated-last-entry", append(append([]byte(nil), valid...), entry(vu(1), vu(2), []byte{5, 1})...)},
		{"truncated-varuint", append(append([]byte(nil), txid...), 0x80, 0x80, 0x80)},
	}
	if _, ok := newPackedUtxos(valid, packedTestTxidLen); !ok {
		t.Fatal("control entry rejected")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if p, ok := newPackedUtxos(tt.body, packedTestTxidLen); ok || p != nil {
				t.Errorf("newPackedUtxos accepted a non-canonical record")
			}
		})
	}
}

// packedPair drives the same operations on an unpacked reference balance and on its packed twin
type packedPair struct {
	t      *testing.T
	ref    *AddrBalance
	packed *AddrBalance
	log    []string
}

func newPackedPair(t *testing.T, utxos []Utxo) *packedPair {
	varBuf := make([]byte, maxPackedBigintBytes)
	src := &AddrBalance{Txs: 3, SentSat: *big.NewInt(70), BalanceSat: *big.NewInt(30), Utxos: utxos}
	rec := packAddrBalance(src, nil, varBuf)
	ref, err := unpackAddrBalance(rec, packedTestTxidLen, addressBalanceDetailUTXOIndexed)
	if err != nil {
		t.Fatal(err)
	}
	hdr, body := splitPackedTestRecord(rec)
	p, ok := newPackedUtxos(append([]byte(nil), body...), packedTestTxidLen)
	if !ok {
		t.Fatal("newPackedUtxos rejected a canonical record")
	}
	hdr.packed = p
	return &packedPair{t: t, ref: ref, packed: hdr}
}

func packedTestCopyUtxo(u *Utxo) *Utxo {
	c := *u
	c.BtxID = append([]byte(nil), u.BtxID...)
	c.ValueSat = *new(big.Int).Set(&u.ValueSat)
	return &c
}

func (pp *packedPair) add(u Utxo) {
	pp.log = append(pp.log, fmt.Sprintf("add %x:%d h%d v%s", u.BtxID[:2], u.Vout, u.Height, u.ValueSat.String()))
	pp.ref.addUtxo(packedTestCopyUtxo(&u))
	pp.packed.addUtxo(packedTestCopyUtxo(&u))
}

func (pp *packedPair) insert(u Utxo) {
	pp.log = append(pp.log, fmt.Sprintf("insertDisconnect %x:%d h%d v%s", u.BtxID[:2], u.Vout, u.Height, u.ValueSat.String()))
	pp.ref.addUtxoInDisconnect(packedTestCopyUtxo(&u))
	pp.packed.addUtxoInDisconnect(packedTestCopyUtxo(&u))
}

func (pp *packedPair) spend(txid []byte, vout int32) bool {
	want := pp.ref.markUtxoAsSpent(txid, vout)
	got := pp.packed.markUtxoAsSpent(txid, vout)
	pp.log = append(pp.log, fmt.Sprintf("spend %x:%d -> ref %v packed %v", txid[:2], vout, want, got))
	if got != want {
		pp.t.Errorf("spend %x:%d found = %v, reference %v", txid[:2], vout, got, want)
	}
	return want
}

func (pp *packedPair) compact() {
	pp.log = append(pp.log, "compactForDisconnect")
	pp.ref.compactForDisconnect()
	pp.packed.compactForDisconnect()
}

func (pp *packedPair) bytesEqual() bool {
	varBuf := make([]byte, maxPackedBigintBytes)
	want := packAddrBalance(pp.ref, nil, varBuf)
	got := packAddrBalance(pp.packed, nil, varBuf)
	if !bytes.Equal(got, want) {
		pp.t.Errorf("packed record differs from reference\n got %x\nwant %x", got, want)
		return false
	}
	return true
}

func packedTestTxid(b byte) []byte {
	txid := make([]byte, packedTestTxidLen)
	txid[0] = b
	txid[31] = 0xBB
	return txid
}

func packedTestUtxo(txid byte, vout int32, height uint32) Utxo {
	return Utxo{BtxID: packedTestTxid(txid), Vout: vout, Height: height, ValueSat: *big.NewInt(int64(txid)*100 + int64(vout))}
}

// packedTestFillers returns n utxos of distinct txids 0x80.. all with vout 9
func packedTestFillers(n int) []Utxo {
	var utxos []Utxo
	for i := 0; i < n; i++ {
		utxos = append(utxos, packedTestUtxo(byte(0x80+i), 9, uint32(100+i)))
	}
	return utxos
}

func Test_packedUtxos_quirkStop(t *testing.T) {
	const A, B = 1, 2
	layout := []Utxo{packedTestUtxo(A, 0, 10), packedTestUtxo(B, 1, 11), packedTestUtxo(A, 1, 12)}
	// with the utxo index on, the lookup of A:1 starts at A:0 and stops at B:1
	pp := newPackedPair(t, append(append([]Utxo(nil), layout...), packedTestFillers(13)...))
	if pp.spend(packedTestTxid(A), 1) {
		t.Error("reference found A:1 with the utxo index on, the quirk is not reproduced")
	}
	pp.bytesEqual()
	if s := pp.packed.packed.stats; s.quirkStops != 1 || s.notFound != 1 || s.spends != 0 {
		t.Errorf("stats = %+v, want 1 quirk stop, 1 not found, 0 spends", s)
	}
	// without the index the linear search finds it
	pp = newPackedPair(t, append([]Utxo(nil), layout...))
	if !pp.spend(packedTestTxid(A), 1) {
		t.Error("reference did not find A:1 by linear search")
	}
	pp.bytesEqual()
	if s := pp.packed.packed.stats; s.quirkStops != 0 || s.spends != 1 {
		t.Errorf("stats = %+v, want 0 quirk stops, 1 spend", s)
	}
}

func Test_packedUtxos_spendCrossesIntoExtras(t *testing.T) {
	const A, B, C = 1, 2, 3
	stored := []Utxo{packedTestUtxo(A, 0, 10), packedTestUtxo(A, 1, 10)}
	stored = append(stored, packedTestFillers(16)...)
	pp := newPackedPair(t, stored)
	// outputs of the same block, A also exists in the stored part
	pp.add(packedTestUtxo(A, 2, 200))
	pp.add(packedTestUtxo(B, 3, 200))
	pp.add(packedTestUtxo(C, 2, 200))
	pp.add(packedTestUtxo(A, 3, 200))
	if !pp.spend(packedTestTxid(A), 2) {
		t.Error("A:2 not found across the stored/extra boundary")
	}
	// A:3 lookup starts at the stored A:0 and stops at the extra B:3
	if pp.spend(packedTestTxid(A), 3) {
		t.Error("A:3 found, expected the stop at B:3")
	}
	if !pp.spend(packedTestTxid(C), 2) {
		t.Error("C:2 not found")
	}
	if !pp.spend(packedTestTxid(A), 1) {
		t.Error("A:1 not found")
	}
	pp.bytesEqual()
}

func Test_packedUtxos_mapOffThenOn(t *testing.T) {
	const A, B, D, E, F = 1, 2, 4, 5, 6
	stored := []Utxo{
		packedTestUtxo(A, 0, 10), packedTestUtxo(B, 1, 10), packedTestUtxo(A, 1, 10),
		packedTestUtxo(D, 0, 11), packedTestUtxo(E, 2, 11), packedTestUtxo(D, 2, 11),
	}
	stored = append(stored, packedTestFillers(11)...)
	pp := newPackedPair(t, stored)
	// insert after A:0 and before B:1, the utxo index is dropped
	pp.insert(packedTestUtxo(A, 0, 9))
	// linear search now finds A:1 past B:1
	if !pp.spend(packedTestTxid(A), 1) {
		t.Error("A:1 not found by linear search after a disconnect insert")
	}
	// an add switches the index back on
	pp.add(packedTestUtxo(F, 0, 300))
	if pp.spend(packedTestTxid(D), 2) {
		t.Error("D:2 found, expected the stop at E:2 with the index back on")
	}
	if !pp.spend(packedTestTxid(F), 0) {
		t.Error("F:0 not found")
	}
	pp.bytesEqual()
	if s := pp.packed.packed.stats; s.inserts != 1 || s.quirkStops != 1 {
		t.Errorf("stats = %+v, want 1 insert, 1 quirk stop", s)
	}
}

func Test_packedUtxos_disconnectInsertOrder(t *testing.T) {
	const A, B, X = 1, 2, 7
	for _, fillers := range []int{0, 20} {
		t.Run(fmt.Sprint("fillers=", fillers), func(t *testing.T) {
			stored := []Utxo{packedTestUtxo(A, 0, 10), packedTestUtxo(A, 2, 10), packedTestUtxo(A, 5, 10), packedTestUtxo(B, 0, 11)}
			stored = append(stored, packedTestFillers(fillers)...)
			pp := newPackedPair(t, stored)
			pp.insert(packedTestUtxo(A, 3, 10))
			pp.insert(packedTestUtxo(X, 7, 12))
			if !pp.bytesEqual() {
				return
			}
			var want []Utxo
			want = append(want, stored[0], stored[1], packedTestUtxo(A, 3, 10), stored[2])
			want = append(want, stored[3:]...)
			want = append(want, packedTestUtxo(X, 7, 12))
			varBuf := make([]byte, maxPackedBigintBytes)
			exp := packAddrBalance(&AddrBalance{Txs: 3, SentSat: *big.NewInt(70), BalanceSat: *big.NewInt(30), Utxos: want}, nil, varBuf)
			if got := packAddrBalance(pp.packed, nil, varBuf); !bytes.Equal(got, exp) {
				t.Errorf("order differs\n got %x\nwant %x", got, exp)
			}
		})
	}
}

func Test_packedUtxos_spentWordBoundary(t *testing.T) {
	utxos := packedTestUtxos(300, nil)
	pp := newPackedPair(t, utxos)
	for _, i := range []int{63, 64, 65, 200} {
		if !pp.spend(utxos[i].BtxID, utxos[i].Vout) {
			t.Errorf("utxo %d not found", i)
		}
	}
	p := pp.packed.packed
	for _, i := range []int{62, 63, 64, 65, 66, 199, 200, 201} {
		want := i == 63 || i == 64 || i == 65 || i == 200
		if p.isSpent(i) != want {
			t.Errorf("isSpent(%d) = %v, want %v", i, p.isSpent(i), want)
		}
	}
	pp.bytesEqual()
}

// setPackedIndexAfterLookups sets packedIndexAfterLookups for the rest of the test
func setPackedIndexAfterLookups(t *testing.T, v int) {
	old := packedIndexAfterLookups
	packedIndexAfterLookups = v
	t.Cleanup(func() { packedIndexAfterLookups = old })
}

func Test_packedUtxos_differential(t *testing.T) {
	t.Run("linear", func(t *testing.T) { packedDifferential(t, false) })
	// the txid index answers every lookup from the first one on
	t.Run("indexed", func(t *testing.T) {
		setPackedIndexAfterLookups(t, 0)
		packedDifferential(t, true)
	})
}

func packedDifferential(t *testing.T, indexed bool) {
	sizes := []int{0, 1, 15, 16, 17, 64, 400}
	huge, _ := new(big.Int).SetString("98765432109876543210987654321", 10)
	var total packedStats
	var insertOps, highWordSpends, sortBranch, filterBranch int
	for seed := int64(1); seed <= 5000; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		pool := make([][]byte, 8)
		for i := range pool {
			pool[i] = make([]byte, packedTestTxidLen)
			rnd.Read(pool[i])
			// a shared 8-byte prefix for some txids exercises the full compare after the prefix fast path
			if i%4 == 1 {
				copy(pool[i], pool[i-1][:8])
			}
		}
		fresh := func() []byte {
			b := make([]byte, packedTestTxidLen)
			rnd.Read(b)
			return b
		}
		height := uint32(1000)
		value := func() big.Int {
			switch rnd.Intn(5) {
			case 0:
				return *big.NewInt(0)
			case 1:
				return *new(big.Int).Add(huge, big.NewInt(rnd.Int63()))
			default:
				return *big.NewInt(rnd.Int63n(1 << 40))
			}
		}
		nextHeight := func() uint32 {
			if rnd.Intn(10) == 0 {
				return height - uint32(rnd.Intn(500))
			}
			height += uint32(rnd.Intn(3))
			return height
		}
		n := sizes[rnd.Intn(len(sizes))]
		stored := make([]Utxo, n)
		for i := range stored {
			stored[i] = Utxo{BtxID: pool[rnd.Intn(len(pool))], Vout: int32(rnd.Intn(6)), Height: nextHeight(), ValueSat: value()}
		}
		pp := newPackedPair(t, stored)
		var spentOutpoints []Utxo
		for op := 0; op < 40; op++ {
			switch kind := rnd.Intn(7); kind {
			case 0:
				pp.add(Utxo{BtxID: fresh(), Vout: int32(rnd.Intn(6)), Height: nextHeight(), ValueSat: value()})
			case 1:
				pp.add(Utxo{BtxID: pool[rnd.Intn(len(pool))], Vout: int32(rnd.Intn(6)), Height: nextHeight(), ValueSat: value()})
			case 2, 5:
				var live []*Utxo
				for i := range pp.ref.Utxos {
					if pp.ref.Utxos[i].Vout >= 0 {
						live = append(live, &pp.ref.Utxos[i])
					}
				}
				if len(live) == 0 {
					continue
				}
				u := live[rnd.Intn(len(live))]
				txid, vout := u.BtxID, u.Vout
				if kind == 5 {
					// same vout, another txid of the pool
					for bytes.Equal(txid, u.BtxID) {
						txid = pool[rnd.Intn(len(pool))]
					}
				}
				if pp.spend(txid, vout) && bytes.Equal(txid, u.BtxID) {
					spentOutpoints = append(spentOutpoints, Utxo{BtxID: txid, Vout: vout})
				}
			case 3:
				if len(spentOutpoints) == 0 {
					continue
				}
				u := spentOutpoints[rnd.Intn(len(spentOutpoints))]
				pp.spend(u.BtxID, u.Vout)
			case 4:
				if rnd.Intn(2) == 0 {
					pp.spend(fresh(), int32(rnd.Intn(6)))
				} else {
					pp.spend(pool[rnd.Intn(len(pool))], int32(rnd.Intn(6)))
				}
			case 6:
				insertOps++
				txid := pool[rnd.Intn(len(pool))]
				if rnd.Intn(4) == 0 {
					txid = fresh()
				}
				pp.insert(Utxo{BtxID: txid, Vout: int32(rnd.Intn(6)), Height: nextHeight(), ValueSat: value()})
			}
		}
		if seed%2 == 0 {
			// classify which branch of compactForDisconnect will run, from the reference list
			sorted := true
			var last uint32
			for _, u := range pp.ref.Utxos {
				if u.Vout < 0 {
					continue
				}
				if u.Height < last {
					sorted = false
				}
				last = u.Height
			}
			switch {
			case !sorted:
				sortBranch++
			case pp.packed.packed.order != nil:
				filterBranch++
			}
			pp.compact()
		}
		p := pp.packed.packed
		for w := 1; w < len(p.spent); w++ {
			if p.spent[w] != 0 {
				highWordSpends++
			}
		}
		if !pp.bytesEqual() || t.Failed() {
			t.Fatalf("seed %d, n %d, ops:\n%s", seed, n, strings.Join(pp.log, "\n"))
		}
		total.appends += p.stats.appends
		total.spends += p.stats.spends
		total.notFound += p.stats.notFound
		total.quirkStops += p.stats.quirkStops
		total.inserts += p.stats.inserts
		total.indexes += p.stats.indexes
	}
	t.Logf("aggregate stats %+v, insertDisconnect ops %d, spent words past the first %d", total, insertOps, highWordSpends)
	t.Logf("compactForDisconnect branches: sort %d, sorted with order %d", sortBranch, filterBranch)
	if sortBranch == 0 || filterBranch == 0 {
		t.Errorf("compactForDisconnect branches not both exercised: sort %d, sorted with order %d", sortBranch, filterBranch)
	}
	if total.quirkStops == 0 || total.inserts == 0 || total.notFound == 0 || total.spends == 0 || insertOps == 0 || highWordSpends == 0 {
		t.Errorf("differential test did not exercise all paths: %+v, insertDisconnect ops %d, spent words past the first %d", total, insertOps, highWordSpends)
	}
	if indexed && total.indexes == 0 {
		t.Errorf("the txid index was never built")
	}
}

func Test_packedUtxos_indexPrefixCollision(t *testing.T) {
	setPackedIndexAfterLookups(t, 0)
	// A, B and C differ only after the 8-byte prefix, D has a prefix of its own
	A, B, C, D := packedTestTxid(1), packedTestTxid(1), packedTestTxid(1), packedTestTxid(2)
	B[20], C[20] = 1, 2
	if txidPrefix(A) != txidPrefix(B) || txidPrefix(A) != txidPrefix(C) || bytes.Equal(A, B) {
		t.Fatal("test txids do not collide")
	}
	u := func(txid []byte, vout int32, height uint32) Utxo {
		return Utxo{BtxID: txid, Vout: vout, Height: height, ValueSat: *big.NewInt(int64(vout) + 1)}
	}
	layout := append(packedTestFillers(16), u(A, 0, 200), u(B, 0, 201), u(B, 1, 202), u(A, 1, 203))
	pp := newPackedPair(t, layout)
	p := pp.packed.packed
	// B is found past A, which holds the indexed position of the shared prefix
	if !pp.spend(B, 1) {
		t.Error("B:1 not found")
	}
	if p.idx == nil {
		t.Fatal("index not built")
	}
	if pp.spend(C, 0) {
		t.Error("C:0 found before it was added")
	}
	if pp.spend(D, 0) {
		t.Error("D:0 found before it was added")
	}
	// C keeps the indexed position of A, D gets a position of its own after the build
	pp.add(u(C, 0, 210))
	pp.add(u(D, 0, 211))
	if _, ok := p.idx.added[txidPrefix(C)]; ok {
		t.Error("an appended prefix that was already indexed was added again")
	}
	if !pp.spend(C, 0) || !pp.spend(D, 0) || !pp.spend(A, 1) || !pp.spend(B, 0) {
		t.Error("an appended or stored utxo was not found")
	}
	// a mid-list insert shifts positions and drops the index, the next lookup builds it again
	pp.insert(u(A, 0, 200))
	if p.idx != nil {
		t.Error("index kept after a mid-list insert")
	}
	// an append turns the utxo index back on, so the spends look up the first position again
	pp.add(u(D, 1, 212))
	pp.spend(A, 0)
	pp.spend(B, 1)
	pp.spend(D, 1)
	if p.stats.indexes != 2 {
		t.Errorf("index built %d times, want 2", p.stats.indexes)
	}
	pp.bytesEqual()
}

func Test_packedUtxos_liveCount(t *testing.T) {
	pp := newPackedPair(t, append(packedTestFillers(20), packedTestUtxo(1, 0, 5), packedTestUtxo(1, 1, 5)))
	p := pp.packed.packed
	if got := p.liveCount(); got != 22 {
		t.Fatalf("liveCount() = %d, want 22", got)
	}
	pp.spend(packedTestTxid(1), 1)
	pp.spend(packedTestTxid(0x80), 9)
	pp.add(packedTestUtxo(2, 0, 6))
	pp.add(packedTestUtxo(2, 1, 6))
	pp.spend(packedTestTxid(2), 1)
	// 22 stored, 2 spent, 2 added, 1 of them spent
	if got, want := p.liveCount(), 21; got != want {
		t.Fatalf("liveCount() = %d, want %d (count() = %d)", got, want, p.count())
	}
}

// A record that the packed form cannot reproduce byte for byte must be loaded unpacked by GetAddrDescBalance.
func Test_GetAddrDescBalance_packedFallback(t *testing.T) {
	d := setupRocksDB(t, &testBitcoinParser{BitcoinParser: bitcoinTestnetParser()})
	defer closeAndDestroyRocksDB(t, d)
	forcePackedBalances(t)

	varBuf := make([]byte, maxPackedBigintBytes)
	src := &AddrBalance{Txs: 4, SentSat: *big.NewInt(70), BalanceSat: *big.NewInt(30), Utxos: packedTestUtxos(5, nil)}
	canonical := packAddrBalance(src, nil, varBuf)
	// the last entry has a vout with a redundant continuation byte, which packAddrBalance would not write
	badEntry := append(append([]byte(nil), packedTestTxid(0x77)...), 0x80, 0x05, 0x02, 0x01, 0x09)
	nonCanonical := append(append([]byte(nil), canonical...), badEntry...)
	keyOK, keyBad := bchain.AddressDescriptor("addr-canonical"), bchain.AddressDescriptor("addr-non-canonical")
	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()
	wb.PutCF(d.cfh[cfAddressBalance], keyOK, canonical)
	wb.PutCF(d.cfh[cfAddressBalance], keyBad, nonCanonical)
	if err := d.WriteBatch(wb); err != nil {
		t.Fatal(err)
	}

	before := packedBalanceLoads.Load()
	ab, err := d.GetAddrDescBalance(keyOK, addressBalanceDetailUTXOIndexed)
	if err != nil || ab == nil {
		t.Fatalf("GetAddrDescBalance(canonical) = %v, %v", ab, err)
	}
	if ab.packed == nil || len(ab.Utxos) != 0 {
		t.Errorf("canonical record was not loaded in packed form: packed %v, %d utxos", ab.packed != nil, len(ab.Utxos))
	}
	if got := packedBalanceLoads.Load(); got != before+1 {
		t.Errorf("packedBalanceLoads = %d, want %d", got, before+1)
	}

	before = packedBalanceLoads.Load()
	ab, err = d.GetAddrDescBalance(keyBad, addressBalanceDetailUTXOIndexed)
	if err != nil || ab == nil {
		t.Fatalf("GetAddrDescBalance(non-canonical) = %v, %v", ab, err)
	}
	if ab.packed != nil {
		t.Error("non-canonical record was loaded in packed form")
	}
	if len(ab.Utxos) != 6 {
		t.Fatalf("got %d utxos, want 6", len(ab.Utxos))
	}
	if u := ab.Utxos[5]; u.Vout != 5 || u.Height != 2 || u.ValueSat.Int64() != 9 || !bytes.Equal(u.BtxID, packedTestTxid(0x77)) {
		t.Errorf("last utxo = %+v", u)
	}
	if got := packedBalanceLoads.Load(); got != before {
		t.Errorf("packedBalanceLoads changed from %d to %d on the fallback", before, got)
	}
}
